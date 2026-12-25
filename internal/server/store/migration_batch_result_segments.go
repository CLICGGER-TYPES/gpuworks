package store

import "gorm.io/gorm"

// createBatchResultSegments creates batch_result_segments for replicated
// partial-result segments of running batches (ADR 0120 decision 1.4).
func createBatchResultSegments(db *gorm.DB) error {
	return db.AutoMigrate(&BatchResultSegment{})
}
