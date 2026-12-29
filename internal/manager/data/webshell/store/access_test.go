package store_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	bizwebshell "github.com/ongridio/ongrid/internal/manager/biz/webshell"
	webshellstore "github.com/ongridio/ongrid/internal/manager/data/webshell/store"
	wsmodel "github.com/ongridio/ongrid/internal/manager/model/webshell"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// The command store also initializes the process-wide vault key.
func TestMain(m *testing.M) {
	if err := os.Setenv("ONGRID_SECRET_KEY", ""); err != nil {
		panic(err)
	}
	if err := os.Setenv("ONGRID_JWT_SECRET", "test-persisted-random-jwt-secret"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func TestCredentialIsolationEncryptionAndHostPin(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := webshellstore.Migrate(db); err != nil {
		t.Fatal(err)
	}
	repo := webshellstore.NewRepo(db)
	access := bizwebshell.NewAccess(repo)
	ctx := context.Background()

	view, err := access.CreateCredential(ctx, 1, 10, "root", "top-secret", 2222)
	if err != nil {
		t.Fatal(err)
	}
	var stored wsmodel.Credential
	if err := db.First(&stored, view.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.PasswordCiphertext == "top-secret" || stored.PasswordCiphertext == "" {
		t.Fatalf("password was not encrypted: %q", stored.PasswordCiphertext)
	}
	if _, err := access.ResolveCredential(ctx, view.ID, 2, 10); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("other user resolved credential: %v", err)
	}
	resolved, err := access.ResolveCredential(ctx, view.ID, 1, 10)
	if err != nil || resolved.Password != "top-secret" || resolved.SSHPort != 2222 {
		t.Fatalf("resolved = %#v, %v", resolved, err)
	}

	err = access.VerifyHostKey(ctx, 1, 10, 2222, "SHA256:first", "")
	var hostErr *bizwebshell.HostKeyError
	if !errors.As(err, &hostErr) || hostErr.Kind != "unknown" {
		t.Fatalf("first host key = %v", err)
	}
	if err := access.VerifyHostKey(ctx, 1, 10, 2222, "SHA256:first", "SHA256:first"); err != nil {
		t.Fatal(err)
	}
	err = access.VerifyHostKey(ctx, 1, 10, 2222, "SHA256:changed", "")
	if !errors.As(err, &hostErr) || hostErr.Kind != "changed" {
		t.Fatalf("changed host key = %v", err)
	}
}

func TestKeyCredentialUpgrade(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	testKeyCredentialUpgrade(t, db)
}

func testKeyCredentialUpgrade(t *testing.T, db *gorm.DB) {
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	ctx := t.Context()
	repo := webshellstore.NewRepo(db)
	access := bizwebshell.NewAccess(repo)
	require.NoError(t, webshellstore.Migrate(db))
	pw, err := access.CreateCredential(ctx, 1, 10, "ops", "test-secret", 2222)
	require.NoError(t, err)
	// Recreate the previous schema with a real encrypted password row in it.
	require.NoError(t, db.Exec("ALTER TABLE webshell_credentials DROP COLUMN private_key_ciphertext").Error)
	require.NoError(t, db.Exec("ALTER TABLE webshell_credentials DROP COLUMN public_key").Error)
	require.NoError(t, webshellstore.Migrate(db))
	key, err := access.GenerateKeyCredential(ctx, 1, 10, "ops", 2222)
	require.NoError(t, err)
	require.Equal(t, "private_key", key.AuthType)
	require.Contains(t, key.PublicKey, "ssh-ed25519 ")
	require.NoError(t, webshellstore.Migrate(db))
	saved, err := repo.GetCredential(ctx, key.ID, 1, 10)
	require.NoError(t, err)
	require.Empty(t, saved.PasswordCiphertext)
	require.NotNil(t, saved.PrivateKeyCiphertext)
	require.Contains(t, *saved.PrivateKeyCiphertext, "v1:")
	require.NotContains(t, *saved.PrivateKeyCiphertext, "PRIVATE KEY")
	got, err := access.ResolveCredential(ctx, key.ID, 1, 10)
	require.NoError(t, err)
	require.NotNil(t, got.PrivateKey)
	require.Empty(t, got.Password)
	got, err = access.ResolveCredential(ctx, pw.ID, 1, 10)
	require.NoError(t, err)
	require.Equal(t, "test-secret", got.Password)
	require.Nil(t, got.PrivateKey)
	_, err = access.ResolveCredential(ctx, key.ID, 2, 10)
	require.ErrorIs(t, err, errs.ErrNotFound)
	_, err = access.ResolveCredential(ctx, key.ID, 1, 11)
	require.ErrorIs(t, err, errs.ErrNotFound)
	require.ErrorIs(t, access.DeleteCredential(ctx, key.ID, 2, 10), errs.ErrNotFound)
	other, err := access.GenerateKeyCredential(ctx, 1, 10, "ops", 22)
	require.NoError(t, err)
	require.NotEqual(t, other.PublicKey, key.PublicKey)
	require.NoError(t, access.DeleteCredential(ctx, key.ID, 1, 10))
	_, err = access.ResolveCredential(ctx, key.ID, 1, 10)
	require.ErrorIs(t, err, errs.ErrNotFound)
}
