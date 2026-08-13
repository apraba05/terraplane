package storage

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/xyzjace/terraplane/pkg/storage/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestDeleteCompletedJobsBeforePreservesRecentAndActiveJobs(t *testing.T) {
	pool, err := gorm.Open(sqlite.Open(t.TempDir()+"/cleanup.db"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, pool.AutoMigrate(&models.Job{}))
	db := &DB{pool: pool}

	cutoff := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	jobs := []models.Job{
		{ID: "old-complete", Status: models.JobStatusSucceeded, CreatedAt: cutoff.Add(-2 * time.Hour), UpdatedAt: cutoff.Add(-time.Hour)},
		{ID: "old-error", Status: models.JobStatusFailed, CreatedAt: cutoff.Add(-2 * time.Hour), UpdatedAt: cutoff.Add(-time.Hour)},
		{ID: "old-running", Status: models.JobStatusRunning, CreatedAt: cutoff.Add(-2 * time.Hour), UpdatedAt: cutoff.Add(-time.Hour)},
		{ID: "new-complete", Status: models.JobStatusSucceeded, CreatedAt: cutoff.Add(-time.Hour), UpdatedAt: cutoff},
	}
	for i := range jobs {
		require.NoError(t, pool.Create(&jobs[i]).Error)
	}

	deleted, err := db.DeleteCompletedJobsBefore(context.Background(), cutoff)
	require.NoError(t, err)
	require.Equal(t, int64(2), deleted)

	var remaining []models.Job
	require.NoError(t, pool.Order("id").Find(&remaining).Error)
	require.Equal(t, []string{"new-complete", "old-running"}, []string{remaining[0].ID, remaining[1].ID})
}
