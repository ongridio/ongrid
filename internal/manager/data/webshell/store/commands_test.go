package store

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/webshell"
	model "github.com/ongridio/ongrid/internal/manager/model/webshell"
)

func TestCommandHistoryEncryptedKeysetAndExpiry(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"))
	if err != nil {
		t.Fatal(err)
	}
	sql, _ := db.DB()
	defer sql.Close()
	for range 2 {
		if err := Migrate(db); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	repo := NewRepo(db)
	history := NewCommands(repo, 24*time.Hour)
	id := uuid.NewString()
	if err := repo.Insert(ctx, &model.Session{ID: id, StartedAt: time.Now(), OngridUserID: 123, SSHUser: "ops", DeviceID: 456}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rows := []biz.CommandEvent{{At: now.Add(-48 * time.Hour), Text: "expired"}, {At: now, Text: "uname -sm"}}
	for range 101 {
		rows = append(rows, biz.CommandEvent{At: now, Text: "systemctl status example"})
	}
	if err := history.Append(ctx, id, rows); err != nil {
		t.Fatal(err)
	}
	var first model.Command
	if err := db.First(&first).Error; err != nil || strings.Contains(first.Ciphertext, "expired") || first.Ciphertext == "" {
		t.Fatal("not encrypted")
	}
	firstPage, err := history.Search(ctx, id, "", 0)
	if err != nil || len(firstPage.Items) != 100 || firstPage.Next == 0 {
		t.Fatalf("page 1: %d %v", len(firstPage.Items), err)
	}
	second, err := history.Search(ctx, "", "", firstPage.Next)
	if err != nil || len(second.Items) != 2 || second.Next != 0 || second.Items[1].Command != "uname -sm" || second.Items[1].UserID != 123 || second.Items[1].SSHUser != "ops" || second.Items[1].DeviceID != 456 {
		t.Fatalf("page 2: %+v %v", second, err)
	}
	found, err := history.Search(ctx, id, "UNAME", 0)
	if err != nil || len(found.Items) != 1 {
		t.Fatal("case insensitive search", err)
	}
	other, err := history.Search(ctx, uuid.NewString(), "", 0)
	if err != nil || len(other.Items) != 0 {
		t.Fatal("wrong session")
	}
	if err := history.expire(ctx); err != nil {
		t.Fatal(err)
	}
	var total int64
	if err := db.Model(&model.Command{}).Count(&total).Error; err != nil || total != 102 {
		t.Fatal("expired rows", total, err)
	}
}

type lostAckStore struct {
	*Commands
	calls int
}

func (s *lostAckStore) Append(ctx context.Context, id string, events []biz.CommandEvent) error {
	s.calls++
	if err := s.Commands.Append(ctx, id, events); err != nil {
		return err
	}
	if s.calls == 1 {
		return errors.New("connection lost after commit")
	}
	return nil
}

func TestCommandRetryAfterCommitAndMigration(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"))
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	// Upgrade two pre-aggregation rows, including the new nullable unique key.
	if err := db.Exec("CREATE TABLE webshell_commands (id integer primary key autoincrement,session_id text NOT NULL,occurred_at datetime NOT NULL,ciphertext text NOT NULL)").Error; err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	for range 2 {
		if err := db.Exec("INSERT INTO webshell_commands(session_id,occurred_at,ciphertext) VALUES(?,?,?)", id, time.Now().UTC(), "legacy").Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := Migrate(db); err != nil {
			t.Fatal(err)
		}
	}
	repo := NewRepo(db)
	if err := repo.Insert(t.Context(), &model.Session{ID: id, StartedAt: time.Now(), SSHUser: "tester"}); err != nil {
		t.Fatal(err)
	}
	store := &lostAckStore{Commands: NewCommands(repo, 24*time.Hour)}
	w := biz.NewCommandWriter(store, id, slog.Default())
	w.Record("pwd")
	w.Record("pwd")
	w.Record("uname")
	if !w.Close() || store.calls != 2 {
		t.Fatalf("attempts=%d", store.calls)
	}
	page, err := store.Search(t.Context(), id, "", 0)
	if err != nil || len(page.Items) != 4 || page.Items[1].Command != "pwd" || page.Items[1].Occurrences != 2 || page.Items[2].Occurrences != 1 {
		t.Fatalf("incorrect retry or migration: %v %+v", err, page)
	}
}
