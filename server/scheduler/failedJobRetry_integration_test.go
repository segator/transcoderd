//go:build integration

package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"transcoder/model"
	"transcoder/server/repository"

	"github.com/google/uuid"
)

func TestConcurrentFailedJobRetryPostgres(t *testing.T) {
	host := os.Getenv("INTEGRATION_PG_HOST")
	if host == "" {
		t.Skip("INTEGRATION_PG_HOST is not set")
	}
	port, err := strconv.Atoi(os.Getenv("INTEGRATION_PG_PORT"))
	if err != nil {
		t.Fatal(err)
	}
	config := &repository.SQLServerConfig{
		Host: host, Port: port, Driver: "postgres",
		User: os.Getenv("INTEGRATION_PG_USER"), Password: os.Getenv("INTEGRATION_PG_PASSWORD"),
		Scheme: os.Getenv("INTEGRATION_PG_DATABASE"),
	}
	dsn := fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=disable", config.Host, config.Port, config.User, config.Password, config.Scheme)
	admin, err := sql.Open(config.Driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	schema := "retry_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	t.Setenv("PGOPTIONS", "-c search_path="+schema)
	repo, err := repository.NewSQLRepository(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	job := &model.Job{Id: uuid.New(), SourcePath: "movie.mkv", TargetPath: "encoded.mkv"}
	if err := repo.AddJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := repo.AddNewTaskEvent(ctx, job.AddEventComplete(model.JobNotification, model.FailedNotificationStatus, svtAllocationFailure)); err != nil {
		t.Fatal(err)
	}
	job = getRetryTestJob(t, repo, job.Id)
	now := job.Events[0].EventTime.Add(5 * time.Minute)

	// Give both schedulers the same failed-job snapshot before either can write.
	snapshotRepo := &retrySnapshotRepository{Repository: repo, ready: make(chan struct{}, 2), release: make(chan struct{})}
	result := make(chan error, 2)
	for range 2 {
		r := &RuntimeScheduler{config: &Config{FailedJobMaxRetries: DefaultFailedJobMaxRetries}, repo: snapshotRepo}
		go func() { result <- r.failedJobMaintenance(ctx, now) }()
	}
	for range 2 {
		select {
		case <-snapshotRepo.ready:
		case err := <-result:
			t.Fatalf("maintenance exited before both snapshots were read: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(snapshotRepo.release)
	for range 2 {
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
	job = getRetryTestJob(t, repo, job.Id)
	if len(job.Events) != 2 || job.Events[0].Message != svtAllocationFailure {
		t.Fatalf("expected the original failure and one retry, got %+v", job.Events)
	}
	queued := job.Events.GetLatestPerNotificationType(model.JobNotification)
	if queued.Status != model.QueuedNotificationStatus || queued.Message != "Automatic retry 1/2 after memory allocation failure" {
		t.Fatalf("queued event did not persist the retry reason: %+v", queued)
	}
}

type retrySnapshotRepository struct {
	repository.Repository
	ready   chan struct{}
	release chan struct{}
}

func (r *retrySnapshotRepository) GetJobsByStatus(ctx context.Context, notificationType model.NotificationType, status model.NotificationStatus) ([]*model.Job, error) {
	jobs, err := r.Repository.GetJobsByStatus(ctx, notificationType, status)
	if err != nil {
		return nil, err
	}
	r.ready <- struct{}{}
	select {
	case <-r.release:
		return jobs, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
