package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/xyzjace/terraplane/config"
	"github.com/xyzjace/terraplane/pkg/log"
	"github.com/xyzjace/terraplane/pkg/webserver"
	"golang.org/x/sync/errgroup"
)

type Manager interface {
	Start(ctx context.Context) error
}

// SchemaChecker verifies the database schema is migrated before serving traffic.
type SchemaChecker interface {
	RequireCurrentSchema(ctx context.Context) error
	DeleteCompletedJobsBefore(ctx context.Context, cutoff time.Time) (int64, error)
}

type manager struct {
	serverShutdownTimer time.Duration
	logger              log.Logger
	server              webserver.Server
	schema              SchemaChecker
	sharedAuthToken     string
	cleanupInterval     time.Duration
	completedRetention  time.Duration
}

func (o *manager) Start(ctx context.Context) error {
	if o.sharedAuthToken == "" {
		return fmt.Errorf("SHARED_AUTH_TOKEN is not configured")
	}
	if o.cleanupInterval < 0 {
		return fmt.Errorf("DATABASE_CLEANUP_INTERVAL must not be negative")
	}
	if o.completedRetention < 0 {
		return fmt.Errorf("DATABASE_COMPLETED_JOB_RETENTION must not be negative")
	}

	if err := o.schema.RequireCurrentSchema(ctx); err != nil {
		return err
	}

	group, ctx := errgroup.WithContext(ctx)

	group.Go(func() error {
		o.logger.Debug("Starting web server")

		err := o.server.Start(ctx)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}

		return err
	})

	group.Go(func() error {
		<-ctx.Done()

		shutdownCtx, cancel := context.WithTimeout(
			context.Background(),
			o.serverShutdownTimer,
		)
		defer cancel()

		return o.server.Shutdown(shutdownCtx)
	})

	if o.cleanupInterval > 0 && o.completedRetention > 0 {
		group.Go(func() error {
			ticker := time.NewTicker(o.cleanupInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				case now := <-ticker.C:
					deleted, err := o.schema.DeleteCompletedJobsBefore(ctx, now.Add(-o.completedRetention))
					if err != nil {
						o.logger.Error("Failed to clean completed database jobs", "error", err)
						continue
					}
					o.logger.Debug("Cleaned completed database jobs", "deleted", deleted)
				}
			}
		})
	}

	if err := group.Wait(); err != nil {
		o.logger.Error(fmt.Sprintf("something went wrong, stopping orchestrator processes: %v", err))
		return err
	}

	return nil
}

func NewManager(config *config.Config, logger log.Logger, server webserver.Server, schema SchemaChecker) Manager {
	return &manager{
		serverShutdownTimer: config.ServerShutdownTimer,
		logger:              logger,
		server:              server,
		schema:              schema,
		sharedAuthToken:     config.SharedAuthToken,
		cleanupInterval:     config.DatabaseCleanupInterval,
		completedRetention:  config.DatabaseCompletedJobRetention,
	}
}
