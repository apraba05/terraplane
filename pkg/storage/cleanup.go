package storage

import (
	"context"
	"time"

	"github.com/xyzjace/terraplane/pkg/storage/models"
)

// DeleteCompletedJobsBefore removes terminal jobs whose last update is older
// than cutoff. Pending and running jobs are retained regardless of age.
func (d *DB) DeleteCompletedJobsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	result := d.pool.WithContext(ctx).
		Where("updated_at < ? AND status IN ?", cutoff, []models.JobStatus{
			models.JobStatusSucceeded,
			models.JobStatusFailed,
		}).
		Delete(&models.Job{})
	if result.Error != nil {
		return 0, result.Error
	}
	return result.RowsAffected, nil
}
