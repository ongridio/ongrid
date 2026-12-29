package dbx

import "gorm.io/gorm"

// CreateWithEnabled inserts a row whose enabled column defaults to true.
// GORM replaces a false bool tagged default:true even with Select("*").
// A top-level field without the tag takes precedence over the embedded field
// on INSERT. The original row still receives generated IDs and timestamps.
// Use only for plain rows without model-level create hooks.
func CreateWithEnabled[T any](db *gorm.DB, record *T, enabled bool) error {
	if record == nil {
		return gorm.ErrInvalidValue
	}
	// Resolve both explicit table names and GORM's naming strategy from T.
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(record); err != nil {
		return err
	}
	row := struct {
		Record  *T `gorm:"embedded"`
		Enabled bool
	}{Record: record, Enabled: enabled}
	return db.Table(stmt.Schema.Table).Create(&row).Error
}
