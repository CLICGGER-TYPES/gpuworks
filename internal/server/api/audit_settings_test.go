package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// unknownCommits answers the next commits with an error of a lost connection,
// whether or not they took effect.
type unknownCommits struct {
	*sql.DB
	left int
	kept bool
}

func (p *unknownCommits) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &unknownCommit{tx, p}, nil
}

type unknownCommit struct {
	*sql.Tx
	pool *unknownCommits
}

func (tx *unknownCommit) Commit() error {
	if tx.pool.left == 0 {
		return tx.Tx.Commit()
	}
	tx.pool.left--
	if tx.pool.kept {
		return errors.Join(tx.Tx.Commit(), driver.ErrBadConn)
	}
	return errors.Join(tx.Tx.Rollback(), driver.ErrBadConn)
}

// A settings change made again after a commit whose outcome is unknown is one
// request with one event, in the main database and in another storage. The
// value is in no column.
func TestARetriedSettingsRequestLeavesOneEvent(t *testing.T) {
	main, err := store.OpenWith(memdb.DSN(t, "main"), bus.New(), store.OpenOptions{Audit: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = main.Close() })
	elsewhere, memory := auditedStore(t)
	for name, c := range map[string]struct {
		st     *store.Store
		events func() (objects []string, text string)
	}{
		"main database": {main, func() (objects []string, text string) {
			var rows []map[string]any
			if err := main.DB().Table("audit_events").Order("id").Find(&rows).Error; err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				objects = append(objects, fmt.Sprint(row["object_id"]))
				for _, v := range row {
					if b, ok := v.([]byte); ok {
						v = string(b)
					}
					text += fmt.Sprint(v) + "\n"
				}
			}
			return objects, text
		}},
		"another storage": {elsewhere, func() (objects []string, text string) {
			for _, e := range memory.Events() {
				objects = append(objects, e.ObjectID)
				text += fmt.Sprintf("%+v\n", e)
			}
			return objects, text
		}},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newTokenRigOn(t, c.st)
			for i, kept := range []bool{false, true} {
				key := fmt.Sprintf("tests.setting%d", i)
				db := c.st.DB()
				plain := db.Statement.ConnPool
				pool, err := db.DB()
				if err != nil {
					t.Fatal(err)
				}
				commits := &unknownCommits{DB: pool, left: 0, kept: kept}
				db.Statement.ConnPool = commits
				// The session renewal of the request may commit before the write.
				injected := false
				if err := db.Callback().Update().Before("gorm:update").Register("tests:unknown", func(tx *gorm.DB) {
					if tx.Statement.Table == "settings" && !injected {
						injected, commits.left = true, 1
					}
				}); err != nil {
					t.Fatal(err)
				}
				rec := rig.do(rig.session, http.MethodPut, "/api/v1/settings/"+key, `"SENTINEL-value"`)
				db.Statement.ConnPool = plain
				if err := db.Callback().Update().Remove("tests:unknown"); err != nil {
					t.Fatal(err)
				}
				if rec.Code != http.StatusOK || !injected || commits.left != 0 {
					t.Fatalf("kept %v: %d %s, injected %v", kept, rec.Code, rec.Body, injected)
				}
				var stored string
				if err := json.Unmarshal([]byte(c.st.GetSetting(store.SettingKey(key))), &stored); err != nil || stored != "SENTINEL-value" {
					t.Fatalf("kept %v: stored %q, %v", kept, stored, err)
				}
				objects, text := c.events()
				if len(objects) != i+1 || objects[i] != key {
					t.Errorf("kept %v: the events are about %v, want one more, about %s", kept, objects, key)
				}
				if strings.Contains(text, "SENTINEL") {
					t.Errorf("an event holds the value:\n%s", text)
				}
			}
			if unreported(c.st) != 0 {
				t.Errorf("%d requests were counted as unreported", unreported(c.st))
			}
		})
	}
}
