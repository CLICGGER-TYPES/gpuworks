package store

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The row primitives a replicated setting (package replicated, whose Rows
// interface *Store satisfies) is read and written through: one settings row
// per setting, read with whether it exists, written under the member write
// admission with the notification it owes. Keys are plain strings there;
// the scheduling fence rows are refused as by SetBusinessSetting.

// ErrSettingChanged refuses a compare-and-set whose expectation the stored
// value no longer meets: another administrator saved it first.
var ErrSettingChanged = errors.New("the setting changed since it was read")

// LookupSettingRow reads one row: its value and whether it exists. A read
// that fails is an error, never "absent".
func (s *Store) LookupSettingRow(key string) (string, bool, error) {
	var st Setting
	err := s.reader().First(&st, "key = ?", key).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return st.Value, true, nil
}

// SaveSettingRow is SetBusinessSetting by a plain key, for a write that is not
// recorded.
func (s *Store) SaveSettingRow(ctx context.Context, key, value string) error {
	return s.setBusinessSetting(ctx, nil, SettingKey(key), value, nil)
}

// SettingRowWriter is the write a replicated setting saves a's change through
// (replicated.Write): SetBusinessSetting that calls committed once the row has
// committed, before a separate audit storage is waited for.
func (s *Store) SettingRowWriter(a Audit) func(ctx context.Context, key, value string, committed func()) error {
	return func(ctx context.Context, key, value string, committed func()) error {
		return s.setBusinessSetting(ctx, &a, SettingKey(key), value, committed)
	}
}

// SeedSettingRow writes value when the row does not exist, under the member
// write admission, and reports whether it wrote. A row that exists is never
// replaced: the first member to seed a key wins.
func (s *Store) SeedSettingRow(ctx context.Context, rowKey, value string) (bool, error) {
	key := SettingKey(rowKey)
	if key == "" {
		return false, errors.New("setting key is required")
	}
	if IsInternalSchedulingSetting(key) {
		return false, ErrInternalSchedulingSetting
	}
	wrote := false
	err := s.withBusinessWriteTx(ctx, func(tx *gorm.DB) error {
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&Setting{Key: string(key), Value: value, UpdatedAt: time.Now().UTC()})
		if result.Error != nil {
			return result.Error
		}
		wrote = result.RowsAffected == 1
		if !wrote {
			return nil
		}
		return saveUnpublishedNotification(tx, CommittedNotification{
			RequestKey: settingNotifyKey(string(key)), ResourceID: string(key), Topic: "setting", Reason: "updated",
		})
	})
	if err != nil {
		return false, err
	}
	if wrote && s.Bus != nil {
		s.Bus.PublishChange("setting", string(key), "updated")
	}
	return wrote, nil
}

// ReplaceSettingRow writes value when unchanged accepts the stored row (raw
// and whether it exists), in one transaction under the member write
// admission, so two administrators saving from the same read cannot both
// win; otherwise it returns ErrSettingChanged and writes nothing.
func (s *Store) ReplaceSettingRow(ctx context.Context, rowKey, value string, unchanged func(raw string, found bool) bool) error {
	key := SettingKey(rowKey)
	if key == "" {
		return errors.New("setting key is required")
	}
	if IsInternalSchedulingSetting(key) {
		return ErrInternalSchedulingSetting
	}
	err := s.withBusinessWriteTx(ctx, func(tx *gorm.DB) error {
		var row Setting
		found := true
		switch err := tx.First(&row, "key = ?", string(key)).Error; {
		case errors.Is(err, gorm.ErrRecordNotFound):
			found = false
		case err != nil:
			return err
		}
		if !unchanged(row.Value, found) {
			return ErrSettingChanged
		}
		return saveBusinessSetting(tx, key, value)
	})
	if err != nil || s.Bus == nil {
		return err
	}
	s.Bus.PublishChange("setting", string(key), "updated")
	return nil
}
