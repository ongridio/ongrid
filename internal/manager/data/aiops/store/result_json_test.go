package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ongridio/ongrid/internal/manager/biz/skill"
	model "github.com/ongridio/ongrid/internal/manager/model/aiops"
	"github.com/ongridio/ongrid/internal/pkg/dbx"
)

func TestResultJSONMigration(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql"} {
		t.Run(dialect, func(t *testing.T) {
			repo := newReasoningTestRepo(t, dialect)
			db := repo.db
			ctx := t.Context()
			require.NoError(t, skill.Migrate(db))
			if dialect == "mysql" {
				// Recreate the pre-upgrade column limits on the isolated test database.
				require.NoError(t, db.Exec("ALTER TABLE skill_executions MODIFY result_json TEXT").Error)
				require.NoError(t, db.Exec("ALTER TABLE aiops_operations MODIFY result_json MEDIUMTEXT").Error)
			}

			const original = `{"ok":true}`
			op := &model.Operation{Kind: "test", State: model.OperationStateSucceeded, ResultJSON: original}
			require.NoError(t, repo.CreateOperation(ctx, op))
			sink := skill.NewGormAuditSink(db)
			now := time.Now().UTC()
			event := skill.AuditEvent{SkillKey: "host_tail_file", Result: json.RawMessage(original), StartedAt: now, FinishedAt: now}
			require.NoError(t, sink.Record(ctx, event))

			migrate := func() error { return dbx.RunMigrations(db, nil, Migrate, skill.Migrate) }
			require.NoError(t, migrate())
			// Audit stores the raw result before chat can replace it with a file reference.
			event.Result = json.RawMessage(`{"lines":["` + strings.Repeat("文", 22000) + `"]}`)
			require.NoError(t, sink.Record(ctx, event))
			require.NoError(t, migrate(), "restarting must preserve large results")

			for _, table := range []string{"skill_executions", "aiops_operations"} {
				columns, err := db.Migrator().ColumnTypes(table)
				require.NoError(t, err)
				var resultType string
				for _, col := range columns {
					if col.Name() == "result_json" {
						resultType = col.DatabaseTypeName()
					}
				}
				require.Equal(t, "longtext", strings.ToLower(resultType), table)
			}

			got, err := repo.GetOperation(ctx, op.ID)
			require.NoError(t, err)
			require.Equal(t, original, got.ResultJSON)
			var audits []skill.SkillExecution
			require.NoError(t, db.Order("id").Find(&audits).Error)
			require.Len(t, audits, 2)
			require.Equal(t, original, audits[0].ResultJSON)
			require.Equal(t, string(event.Result), audits[1].ResultJSON)
		})
	}
}
