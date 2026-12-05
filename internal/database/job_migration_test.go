package database

import (
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"quill/internal/models"
)

func TestRepeatedJobMigrationLeavesSchemaAlone(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	migrate := func() int {
		t.Helper()
		if err := db.AutoMigrate(&models.TranscriptionJob{}); err != nil {
			t.Fatal(err)
		}
		var version int
		if err := db.Raw("PRAGMA schema_version").Scan(&version).Error; err != nil {
			t.Fatal(err)
		}
		return version
	}
	before := migrate()
	if err := db.Exec("INSERT INTO transcription_jobs (id, audio_path, transcript) VALUES ('saved','memo','edited')").Error; err != nil {
		t.Fatal(err)
	}
	if after := migrate(); after != before {
		t.Errorf("unchanged job model modified schema on restart (%d -> %d)", before, after)
	}
	var count int64
	if err := db.Table("transcription_jobs").Where("id='saved' AND transcript='edited' AND patience=1 AND length_penalty=1 AND logprob_threshold=-1").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("saved transcript or numeric defaults changed: count=%d err=%v", count, err)
	}
}
