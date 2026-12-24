package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"transcoder/helper"
	"transcoder/model"
	"transcoder/server/repository"
	"transcoder/worker/ffmpeg"

	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
)

const DefaultFailedJobMaxRetries = 2

var (
	videoCodecNameEx = regexp.MustCompile(`(?i)(^|[^a-z0-9])(x264|h264|x265|h265|hevc|av1|vp8|vp9|mpeg-4|mpeg-1|mpeg-2|mpeg|xvid|divx|vc-1|wmv3|mp43)([^a-z0-9]|$)`)
	ac3ex            = regexp.MustCompile(`(?i)(ac3|eac3|pcm|flac|mp2|dts|mp3|truehd|wma|vorbis|opus|mpeg audio)`)
)

type Scheduler interface {
	Run(wg *sync.WaitGroup, ctx context.Context)
	ScheduleJobRequests(ctx context.Context, jobRequest *model.JobRequest) (*ScheduleJobRequestResult, error)
	GetUploadJobWriter(ctx context.Context, uuid string, workerName string, assignmentID *int) (*UploadJobStream, error)
	GetDownloadJobWriter(ctx context.Context, uuid string, workerName string, assignmentID *int) (*DownloadJobStream, error)
	GetChecksum(ctx context.Context, uuid string) (string, error)
	RequestJob(ctx context.Context, workerName string) (*model.RequestJobResponse, error)
	GetWorkerMaxActiveJobs(ctx context.Context, workerName string) (*int, error)
	SetWorkerMaxActiveJobs(ctx context.Context, workerName string, max int) error
	GetWorkerSettings(ctx context.Context, name string) (*model.WorkerSettings, error)
	GetWorkerControl(context.Context, string) (*model.WorkerControl, error)
	ControlWorker(context.Context, string, string, ...string) (*model.WorkerControl, error)
	AckWorkerControl(context.Context, string, model.WorkerControlAck) error
	SetWorkerSettings(ctx context.Context, name string, settings model.WorkerSettings) error
	HandleWorkerEvent(ctx context.Context, taskEvent *model.EnvelopEvent) error
	CancelJob(ctx context.Context, id string) error
	GetJob(ctx context.Context, id string) (*model.Job, error)
	GetDashboard(ctx context.Context, hours int, ranges ...model.DashboardRange) (*model.Dashboard, error)
	GetDashboardJobs(ctx context.Context, query model.DashboardJobsQuery) (*model.DashboardJobPage, error)
	ListQueuedJobs(ctx context.Context) (model.QueueSnapshot, error)
}

type Config struct {
	ScheduleTime           time.Duration `mapstructure:"scheduleTime"`
	JobTimeout             time.Duration `mapstructure:"jobTimeout"`
	FailedJobMaxRetries    int           `mapstructure:"failedJobMaxRetries"`
	SourcePath             string        `mapstructure:"sourcePath"`
	DeleteSourceOnComplete bool          `mapstructure:"deleteOnComplete"`
	MinFileSize            int64         `mapstructure:"minFileSize"`
}

type RuntimeScheduler struct {
	config          *Config
	repo            repository.Repository
	checksumMu      sync.RWMutex
	pathChecksumMap map[string]string
	jobRequestMu    sync.Mutex
	jobIntakeMu     sync.Mutex
	sourceReadGuard sourceReadGuard
}

func (r *RuntimeScheduler) ListQueuedJobs(ctx context.Context) (model.QueueSnapshot, error) {
	return r.repo.ListQueuedJobs(ctx)
}

func (r *RuntimeScheduler) RequestJob(ctx context.Context, workerName string) (*model.RequestJobResponse, error) {
	r.jobRequestMu.Lock()
	defer r.jobRequestMu.Unlock()
	video, err := r.repo.RetrieveQueuedJob(ctx)
	if err != nil {
		if errors.Is(err, repository.ErrElementNotFound) {
			return nil, ErrNoJobsAvailable
		}
		return nil, err
	}
	if video == nil {
		return nil, nil
	}
	newEvent := video.AddEvent(model.JobNotification, model.AssignedNotificationStatus)
	newEvent.WorkerName = workerName
	if err = r.repo.AddNewTaskEvent(ctx, newEvent); err != nil {
		return nil, err
	}

	task := &model.RequestJobResponse{
		Id:      video.Id,
		EventID: video.Events.GetLatest().EventID,
		Name:    filepath.Base(video.SourcePath),
	}
	log.WithFields(log.Fields{
		"job_id":      video.Id.String(),
		"worker":      workerName,
		"source_path": video.SourcePath,
	}).Infof("Job assigned to %s", workerName)
	return task, nil
}

func (r *RuntimeScheduler) HandleWorkerEvent(ctx context.Context, envelopedEvent *model.EnvelopEvent) error {
	if err := r.processEvent(ctx, envelopedEvent); err != nil {
		return err
	}
	return nil
}

func (r *RuntimeScheduler) CancelJob(ctx context.Context, id string) error {
	job, err := r.repo.GetJob(ctx, id)
	if err != nil {
		return err
	}

	status := job.Events.GetStatus()
	switch status {
	case model.CompletedNotificationStatus:
		return fmt.Errorf("job already completed")
	case model.FailedNotificationStatus:
		return fmt.Errorf("job is failed")
	case model.CanceledNotificationStatus:
		return fmt.Errorf("job already canceled")
	case model.AssignedNotificationStatus, model.StartedNotificationStatus:
		newEvent := job.AddEventComplete(model.JobNotification, model.CanceledNotificationStatus, "Job canceled by user")
		err = r.repo.AddNewTaskEvent(ctx, newEvent)
		if err != nil {
			return err
		}
	}
	return fmt.Errorf("job %s is in unknown state", id)
}

func (r *RuntimeScheduler) GetJob(ctx context.Context, id string) (*model.Job, error) {
	return r.repo.GetJob(ctx, id)
}

func (r *RuntimeScheduler) GetWorkerMaxActiveJobs(ctx context.Context, workerName string) (*int, error) {
	return r.repo.GetWorkerMaxActiveJobs(ctx, workerName)
}

func (r *RuntimeScheduler) GetWorkerSettings(ctx context.Context, name string) (*model.WorkerSettings, error) {
	return r.repo.GetWorkerSettings(ctx, name)
}

func (r *RuntimeScheduler) SetWorkerSettings(ctx context.Context, name string, settings model.WorkerSettings) error {
	if err := settings.ValidateWrite(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidWorkerSettings, err)
	}
	worker, err := r.repo.GetWorker(ctx, name)
	if err != nil && !errors.Is(err, repository.ErrElementNotFound) {
		return err
	}
	if worker != nil && worker.Runtime != nil && worker.Runtime.ManagedProfile {
		total := 0
		if settings.Independent() {
			total, _ = settings.Total()
		} else {
			total = *settings.MaxActiveJobs
		}
		incompatible := settings.Independent() && ((worker.Runtime.Encoder == "av1_nvenc" && *settings.CPUJobs > 0) || (worker.Runtime.Encoder != "av1_nvenc" && *settings.GPUJobs > 0))
		if total > 64 || incompatible {
			return fmt.Errorf("%w: Windows profiles keep their configured encoder class and support up to 64 jobs", ErrInvalidWorkerSettings)
		}
	}
	return r.repo.SetWorkerSettings(ctx, name, settings)
}

func (r *RuntimeScheduler) GetDashboardJobs(ctx context.Context, query model.DashboardJobsQuery) (*model.DashboardJobPage, error) {
	return r.repo.GetDashboardJobs(ctx, query)
}

func (r *RuntimeScheduler) GetDashboard(ctx context.Context, hours int, ranges ...model.DashboardRange) (*model.Dashboard, error) {
	return r.repo.GetDashboard(ctx, hours, time.Now().UTC(), ranges...)
}

func (r *RuntimeScheduler) SetWorkerMaxActiveJobs(ctx context.Context, workerName string, max int) error {
	return r.repo.SetWorkerMaxActiveJobs(ctx, workerName, max)
}

func (r *RuntimeScheduler) processEvent(ctx context.Context, event *model.EnvelopEvent) error {
	var err error
	switch event.EventType {
	case model.PingEvent:
		pingEvent := model.PingEventType{}
		if err = json.Unmarshal(event.EventData, &pingEvent); err != nil {
			return err
		}
		return r.repo.PingServerUpdate(ctx, event.RemoteAddr, pingEvent)
	case model.NotificationEvent:
		taskEvent := model.TaskEventType{}
		if err = json.Unmarshal(event.EventData, &taskEvent); err != nil {
			return err
		}
		err = r.repo.WithTransaction(ctx, func(ctx context.Context, tx repository.Repository) error {
			if err := tx.LockJob(ctx, taskEvent.JobId.String()); err != nil {
				if errors.Is(err, repository.ErrElementNotFound) {
					return ErrAssignmentExpired
				}
				return err
			}
			video, err := tx.GetJob(ctx, taskEvent.JobId.String())
			if err != nil {
				return err
			}
			replay, err := validateLegacyNotification(video, &taskEvent)
			if err != nil || replay {
				return err
			}
			if taskEvent.IsCompleted() {
				if err := r.completeJob(ctx, tx, &taskEvent); err != nil {
					return err
				}
			}
			return tx.AddNewTaskEvent(ctx, &taskEvent)
		})
		if err != nil {
			return err
		}
		if taskEvent.IsCompleted() {
			return r.cleanupLegacyCompletion(ctx, taskEvent.JobId.String(), taskEvent.AssignmentEventID)
		}
	case model.ProgressEvent:
		taskProgress := model.TaskProgressType{}
		if err = json.Unmarshal(event.EventData, &taskProgress); err != nil {
			return err
		}
		if taskProgress.Status != model.ProgressingTaskProgressTypeStatus {
			if err = r.repo.DeleteProgressJob(ctx, taskProgress.ProgressID, taskProgress.NotificationType); err != nil {
				return err
			}
			return nil
		}
		if err = r.repo.ProgressJob(ctx, &taskProgress); err != nil {
			return err
		}

	default:
		return fmt.Errorf("unknown event type %s", event.EventType)
	}
	return nil
}

func (r *RuntimeScheduler) completeJob(ctx context.Context, tx repository.Repository, jobEvent *model.TaskEventType) error {
	video, err := tx.GetJob(ctx, jobEvent.JobId.String())
	if err != nil {
		return err
	}
	if !filepath.IsLocal(video.SourcePath) || !filepath.IsLocal(video.TargetPath) {
		return fmt.Errorf("job %s has a non-local source or target path", jobEvent.JobId)
	}
	sourcePath := filepath.Join(r.config.SourcePath, video.SourcePath)
	stagingPath, err := uploadAssignmentStagingPath(r.config.SourcePath, video.SourcePath, video.Id.String(), jobEvent.AssignmentEventID)
	if err != nil {
		return err
	}
	legacyStagingPath := filepath.Join(uploadStagingDirectory(r.config.SourcePath), uploadStagingName(video.Id.String()))
	target := filepath.Join(r.config.SourcePath, video.TargetPath)
	l := log.WithFields(log.Fields{
		"job_id":      jobEvent.JobId.String(),
		"source_path": sourcePath,
		"target_path": target,
	})
	probePath := stagingPath
	if _, err := os.Stat(stagingPath); errors.Is(err, os.ErrNotExist) {
		if jobEvent.AssignmentEventID != nil {
			return fmt.Errorf("assigned upload staging file is missing: %w", err)
		} else if _, legacyErr := os.Stat(legacyStagingPath); legacyErr == nil {
			if err := copyUploadToDestinationFilesystem(legacyStagingPath, stagingPath); err != nil {
				l.Warnf("could not migrate legacy upload staging file to destination filesystem: %v", err)
				return err
			}
		} else if errors.Is(legacyErr, os.ErrNotExist) {
			probePath = target
		} else {
			return legacyErr
		}
	} else if err != nil {
		return err
	}
	probe, err := probeOutput(ctx, probePath)
	if err != nil {
		l.Warnf("uploaded target cannot be verified: %v", err)
		return err
	}
	codec := ""
	mediaProbe := &model.MediaProbe{}
	if probe.Format.Duration != "" {
		mediaProbe.DurationSeconds, _ = strconv.ParseFloat(probe.Format.Duration, 64)
	}
	for _, stream := range probe.Streams {
		mediaProbe.Streams = append(mediaProbe.Streams, model.MediaStream{CodecType: stream.CodecType, CodecName: stream.CodecName, Width: stream.Width, Height: stream.Height, Language: stream.Tags.Language, Title: stream.Tags.Title})
		if codec == "" && stream.CodecType == "video" {
			codec = stream.CodecName
		}
	}
	if codec == "" {
		return fmt.Errorf("uploaded target does not contain a video stream")
	}
	desiredPath := filepath.Join(r.config.SourcePath, outputNameForCodec(video.SourcePath, codec))
	finalPath, linkErr := linkOutputWithoutOverwrite(probePath, desiredPath, filepath.Join(r.config.SourcePath, video.SourcePath))
	if linkErr != nil {
		l.Warnf("could not publish verified upload as final output: %v", linkErr)
		return linkErr
	}
	if err := setSharedOutputPermissions(finalPath); err != nil {
		l.Warnf("could not set permissions on published output: %v", err)
		return err
	}
	target = finalPath
	video.TargetPath, err = filepath.Rel(r.config.SourcePath, finalPath)
	if err != nil {
		if !samePath(finalPath, probePath) {
			_ = os.Remove(finalPath)
		}
		return err
	}
	targetStat, err := os.Stat(target)
	if err != nil {
		l.Warnf("target path cannot be found: %v", err)
		return err
	}
	video.TargetSize = targetStat.Size()
	video.TargetProbe = mediaProbe

	err = tx.UpdateJob(ctx, video)
	if err != nil {
		if !samePath(finalPath, probePath) {
			_ = os.Remove(target)
		}
		l.Warnf("target job can not be updated because %v", err)
		return err
	}
	l.Infof("Job completed")

	return nil
}

func (r *RuntimeScheduler) cleanupLegacyCompletion(ctx context.Context, id string, assignmentID *int) error {
	video, err := r.repo.GetJob(ctx, id)
	if err != nil {
		return err
	}
	staging, err := uploadAssignmentStagingPath(r.config.SourcePath, video.SourcePath, id, assignmentID)
	if err != nil {
		return err
	}
	legacy := filepath.Join(uploadStagingDirectory(r.config.SourcePath), uploadStagingName(id))
	final := filepath.Join(r.config.SourcePath, video.TargetPath)
	paths := []string{staging}
	if assignmentID == nil {
		paths = append(paths, legacy)
	}
	for _, path := range paths {
		if !samePath(path, final) {
			if err := removeUploadStagingFile(path); err != nil {
				log.WithError(err).Warn("Final output saved but upload staging cleanup failed")
			}
		}
	}
	if r.config.DeleteSourceOnComplete {
		if err := os.Remove(filepath.Join(r.config.SourcePath, video.SourcePath)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove source after successful output finalization: %w", err)
		}
	}
	return nil
}

func NewScheduler(config *Config, repo repository.Repository) (*RuntimeScheduler, error) {
	if config.FailedJobMaxRetries < 0 {
		return nil, fmt.Errorf("server.scheduler.failedJobMaxRetries must be nonnegative, got %d", config.FailedJobMaxRetries)
	}
	runtimeScheduler := &RuntimeScheduler{
		config:          config,
		repo:            repo,
		pathChecksumMap: make(map[string]string),
	}

	return runtimeScheduler, nil
}

func (r *RuntimeScheduler) Run(wg *sync.WaitGroup, ctx context.Context) {
	log.Info("Starting Scheduler...")
	r.start(ctx)
	log.Info("Started Scheduler...")
	wg.Add(1)
	go func() {
		<-ctx.Done()
		log.Info("Stopping Scheduler...")
		r.stop()
		wg.Done()
	}()
}

func (r *RuntimeScheduler) start(ctx context.Context) {
	go r.scheduleRoutine(ctx)
}

func (r *RuntimeScheduler) scheduleRoutine(ctx context.Context) {
	progressTicker := time.NewTicker(time.Minute * 1)
	maintenanceTicker := time.NewTicker(r.config.ScheduleTime)
	defer progressTicker.Stop()
	defer maintenanceTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-progressTicker.C:
			if err := r.progressJobMaintenance(ctx); err != nil {
				log.Errorf("Error on progress job maintenance: %s", err)
			}
		case <-maintenanceTicker.C:
			if err := r.jobMaintenance(ctx); err != nil {
				log.Errorf("Error on job maintenance: %s", err)
			}
		}
	}
}

type JobRequestResult struct {
	jobRequest *model.JobRequest
	errors     []string
}

func (r *RuntimeScheduler) createNewJobRequestByJobRequestDirectory(ctx context.Context, parentJobRequest *model.JobRequest, searchJobRequestChan chan<- *JobRequestResult) {
	defer close(searchJobRequestChan)
	err := filepath.Walk(filepath.Join(r.config.SourcePath, parentJobRequest.SourcePath), func(pathFile string, f os.FileInfo, err error) error {
		var jobRequestErrors []string
		select {
		case <-ctx.Done():
			return fmt.Errorf("search for new Jobs canceled")
		default:
			if f.IsDir() {
				if pathFile == filepath.Join(r.config.SourcePath, ".transcoderd-upload") {
					return filepath.SkipDir
				}
				return nil
			}
			if f.Size() < r.config.MinFileSize {
				jobRequestErrors = append(jobRequestErrors, fmt.Sprintf("%s File Size bigger than %d", pathFile, r.config.MinFileSize))
			}
			extension := filepath.Ext(f.Name())[1:]
			if !helper.ValidExtension(extension) {
				jobRequestErrors = append(jobRequestErrors, fmt.Sprintf("%s Invalid Extension %s", pathFile, extension))
			}

			relativePathSource, err := filepath.Rel(r.config.SourcePath, filepath.FromSlash(pathFile))
			if err != nil {
				jobRequestErrors = append(jobRequestErrors, err.Error())
			}

			relativePathTarget := formatTargetName(relativePathSource)
			if relativePathTarget == relativePathSource {
				ext := filepath.Ext(relativePathTarget)
				relativePathTarget = strings.Replace(relativePathTarget, ext, "_encoded.mkv", 1)
			}

			searchJobRequestChan <- &JobRequestResult{
				jobRequest: &model.JobRequest{
					SourcePath:     relativePathSource,
					SourceSize:     f.Size(),
					TargetPath:     relativePathTarget,
					ForceCompleted: parentJobRequest.ForceCompleted,
					ForceFailed:    parentJobRequest.ForceFailed,
					ForceAssigned:  parentJobRequest.ForceAssigned,
				},
				errors: jobRequestErrors,
			}
		}
		return nil
	})
	if err != nil {
		log.Errorf("error on search for new Jobs %s", err)
		return
	}
}

type ScheduleJobRequestResult struct {
	ScheduledJobs    []*model.Job             `json:"scheduled"`
	FailedJobRequest []*model.JobRequestError `json:"failed"`
	SkippedFiles     []*model.JobRequestError `json:"skipped"`
}

func (r *RuntimeScheduler) scheduleJobRequest(ctx context.Context, jobRequest *model.JobRequest) (job *model.Job, err error) {
	r.jobIntakeMu.Lock()
	defer r.jobIntakeMu.Unlock()
	return r.scheduleJobRequestLocked(ctx, jobRequest)
}

// scheduleJobRequestLocked requires jobIntakeMu so reviewed and legacy intake
// share the same duplicate check and atomic per-file persistence.
func (r *RuntimeScheduler) scheduleJobRequestLocked(ctx context.Context, jobRequest *model.JobRequest) (job *model.Job, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l := log.WithFields(log.Fields{
		"source_path": jobRequest.SourcePath,
	})
	var staleUploads []string
	err = r.repo.WithTransaction(ctx, func(ctx context.Context, tx repository.Repository) error {
		job, err = tx.GetJobByPath(ctx, jobRequest.SourcePath)
		if err != nil {
			return err
		}

		// Assignment changes use the same row lock as notification and upload
		// publication, so a timed-out worker cannot publish after reassignment.
		if job != nil {
			if err := tx.LockJob(ctx, job.Id.String()); err != nil {
				return err
			}
			job, err = tx.GetJob(ctx, job.Id.String())
			if err != nil {
				return err
			}
		}
		var eventsToAdd []*model.TaskEventType
		if job == nil {
			job, err = r.newJob(ctx, tx, jobRequest)
			if err != nil {
				return err
			}
			eventsToAdd = job.Events
		} else {
			// If job exist we check if we can retry the job
			eventsToAdd, err = r.updateJobByRequest(job, jobRequest)
			if err != nil {
				return err
			}
			if jobRequest.ForceAssigned {
				var assigned *model.TaskEventType
				for _, event := range job.Events {
					if event.NotificationType == model.JobNotification && event.Status == model.AssignedNotificationStatus &&
						(assigned == nil || event.EventID > assigned.EventID) {
						assigned = event
					}
				}
				var id *int
				if assigned != nil {
					id = &assigned.EventID
				}
				stage, err := uploadAssignmentStagingPath(r.config.SourcePath, job.SourcePath, job.Id.String(), id)
				if err != nil {
					return err
				}
				if id != nil {
					// Legacy shared staging paths cannot safely be removed after
					// commit: an older worker may already be writing a new run.
					staleUploads = []string{stage}
				}
			}

			if jobRequest.SourceProbe != nil {
				job.SourceSize, job.SourceProbe = jobRequest.SourceSize, jobRequest.SourceProbe
				job.TargetSize, job.TargetProbe = 0, nil
				if err := tx.UpdateJob(ctx, job); err != nil {
					return err
				}
			}
		}

		for _, taskEvent := range eventsToAdd {
			err = tx.AddNewTaskEvent(ctx, taskEvent)
			if err != nil {
				return err
			}
			l.WithField("job_id", job.Id.String()).Infof("job is now %s", taskEvent.Status)
		}

		return nil
	})
	if err == nil {
		for _, path := range staleUploads {
			if cleanupErr := removeUploadStagingFile(path); cleanupErr != nil {
				log.WithError(cleanupErr).WithField("path", path).Warn("Could not remove stale staged upload")
			}
		}
	}
	return job, err
}

func (r *RuntimeScheduler) newJob(ctx context.Context, tx repository.Repository, jobRequest *model.JobRequest) (*model.Job, error) {
	l := log.WithFields(log.Fields{
		"source_path": jobRequest.SourcePath,
	})
	newUUID, _ := uuid.NewUUID()
	job := &model.Job{
		SourcePath: jobRequest.SourcePath,
		SourceSize: jobRequest.SourceSize,
		TargetPath: jobRequest.TargetPath,
		Id:         newUUID,
	}

	sourcePath := filepath.Join(r.config.SourcePath, jobRequest.SourcePath)
	job.SourceProbe = jobRequest.SourceProbe
	if job.SourceProbe == nil {
		probeData, err := ffmpeg.ExtractFFProbeData(ctx, sourcePath)
		if err != nil {
			l.Warnf("failed to ffprobe source file: %v", err)
		} else {
			job.SourceProbe = ffmpeg.ProbeDataToMediaProbe(probeData)
		}
	}

	l.WithField("job_id", job.Id.String()).Info("Creating new job")
	err := tx.AddJob(ctx, job)
	if err != nil {
		return nil, err
	}
	job.AddEvent(model.JobNotification, model.QueuedNotificationStatus)
	return job, nil
}

func (r *RuntimeScheduler) ScheduleJobRequests(ctx context.Context, jobRequest *model.JobRequest) (result *ScheduleJobRequestResult, returnError error) {
	result = &ScheduleJobRequestResult{}
	searchJobRequestChan := make(chan *JobRequestResult, 10)
	_, returnError = os.Stat(filepath.Join(r.config.SourcePath, jobRequest.SourcePath))
	if os.IsNotExist(returnError) {
		return nil, returnError
	}

	go r.createNewJobRequestByJobRequestDirectory(ctx, jobRequest, searchJobRequestChan)

	for jobRequestResponse := range searchJobRequestChan {
		var err error
		var video *model.Job
		if jobRequestResponse.errors == nil {
			video, err = r.scheduleJobRequest(ctx, jobRequestResponse.jobRequest)
			if err == nil {
				video.Events = nil
			}
		} else {
			b, _ := json.Marshal(jobRequestResponse.errors)
			err = errors.New(string(b))
		}
		if err != nil {
			if errors.Is(err, ErrorFileSkipped) {
				result.SkippedFiles = append(result.SkippedFiles, &model.JobRequestError{
					JobRequest: *jobRequestResponse.jobRequest,
					Error:      errors.Unwrap(err).Error(),
				})
			} else {
				result.FailedJobRequest = append(result.FailedJobRequest, &model.JobRequestError{
					JobRequest: *jobRequestResponse.jobRequest,
					Error:      err.Error(),
				})
			}
		} else {
			result.ScheduledJobs = append(result.ScheduledJobs, video)
		}
	}
	return result, returnError
}

func (r *RuntimeScheduler) isValidStremeableJob(ctx context.Context, uuid string, workerName string) (*model.Job, error) {
	video, err := r.repo.GetJob(ctx, uuid)
	if err != nil {
		return nil, err
	}
	te := video.Events.GetLatestPerNotificationType(model.JobNotification)
	if te == nil {
		return nil, fmt.Errorf("%w: job has no assignment", ErrorStreamNotAllowed)
	}
	if te.Status != model.StartedNotificationStatus {
		return nil, fmt.Errorf("%w: job is in status %s", ErrorStreamNotAllowed, te.Status)
	}
	if te.WorkerName != workerName {
		return nil, fmt.Errorf("%w: job is not assigned to worker %s", ErrorStreamNotAllowed, workerName)
	}
	return video, nil
}
func (r *RuntimeScheduler) GetDownloadJobWriter(ctx context.Context, uuid string, workerName string, assignmentID *int) (*DownloadJobStream, error) {
	video, err := r.isValidStremeableJob(ctx, uuid, workerName)
	if err != nil {
		if assignmentID != nil && errors.Is(err, ErrorStreamNotAllowed) {
			return nil, ErrAssignmentExpired
		}
		return nil, err
	}
	if assignmentID != nil {
		var assigned *model.TaskEventType
		for _, event := range video.Events {
			if event.NotificationType == model.JobNotification && event.Status == model.AssignedNotificationStatus &&
				(assigned == nil || event.EventID > assigned.EventID) {
				assigned = event
			}
		}
		if assigned == nil || assigned.EventID != *assignmentID {
			return nil, ErrAssignmentExpired
		}
	}
	if !filepath.IsLocal(video.SourcePath) {
		return nil, fmt.Errorf("job %s has a non-local source path", video.Id)
	}
	assignment := sourceReadAssignment{jobID: uuid, eventID: video.Events.GetLatestPerNotificationType(model.JobNotification).EventID}
	if r.sourceReadGuard.isBlocked(assignment, time.Now()) {
		return nil, fmt.Errorf("%w: source read failed for this assignment", ErrorJobNotFound)
	}
	filePath := filepath.Join(r.config.SourcePath, video.SourcePath)
	markReadFailure := func(readErr error) {
		r.sourceReadGuard.block(assignment, time.Now())
		log.WithError(readErr).WithFields(log.Fields{"job_id": uuid, "source_path": video.SourcePath}).Error("Source read failed; blocking further downloads for this assignment")
	}
	downloadFile, err := os.Open(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrorJobNotFound
		}
		if errors.Is(err, syscall.EIO) {
			markReadFailure(err)
			return nil, fmt.Errorf("%w: source cannot be opened", ErrorJobNotFound)
		}
		return nil, err
	}
	dfStat, err := downloadFile.Stat()
	if err != nil {
		_ = downloadFile.Close()
		if errors.Is(err, syscall.EIO) {
			markReadFailure(err)
			return nil, fmt.Errorf("%w: source cannot be inspected", ErrorJobNotFound)
		}
		return nil, err
	}
	return &DownloadJobStream{
		JobStream: &JobStream{
			video: video,
			file:  downloadFile,
			path:  filePath,
			checksumPublisher: func(checksum PathChecksum) {
				r.checksumMu.Lock()
				defer r.checksumMu.Unlock()
				if r.pathChecksumMap == nil {
					r.pathChecksumMap = make(map[string]string)
				}
				r.pathChecksumMap[checksum.path] = checksum.checksum
			},
		},
		FileSize:    dfStat.Size(),
		FileName:    dfStat.Name(),
		onReadError: markReadFailure,
	}, nil

}

func (r *RuntimeScheduler) GetUploadJobWriter(ctx context.Context, jobID string, workerName string, assignmentID *int) (*UploadJobStream, error) {
	parsedJobID, err := uuid.Parse(jobID)
	if err != nil {
		return nil, fmt.Errorf("invalid job ID %q: %w", jobID, err)
	}
	video, err := r.isValidStremeableJob(ctx, parsedJobID.String(), workerName)
	if err != nil {
		if assignmentID != nil && errors.Is(err, ErrorStreamNotAllowed) {
			return nil, ErrAssignmentExpired
		}
		return nil, err
	}
	started := video.Events.GetLatestPerNotificationType(model.JobNotification)
	var assigned *model.TaskEventType
	for _, event := range video.Events {
		if event.NotificationType == model.JobNotification && event.Status == model.AssignedNotificationStatus &&
			(assigned == nil || event.EventID > assigned.EventID) {
			assigned = event
		}
	}
	if assignmentID != nil && (assigned == nil || *assignmentID != assigned.EventID) {
		return nil, ErrAssignmentExpired
	}
	if !filepath.IsLocal(video.SourcePath) {
		return nil, fmt.Errorf("job %s has a non-local source path", video.Id)
	}
	if !filepath.IsLocal(video.TargetPath) {
		return nil, fmt.Errorf("job %s has a non-local target path", video.Id)
	}

	temporalPath, err := uploadAssignmentStagingPath(r.config.SourcePath, video.SourcePath, video.Id.String(), assignmentID)
	if err != nil {
		return nil, err
	}
	stagingName, err := filepath.Rel(r.config.SourcePath, temporalPath)
	if err != nil || !filepath.IsLocal(stagingName) {
		return nil, fmt.Errorf("resolve upload staging path for job %s", video.Id)
	}
	err = os.MkdirAll(filepath.Dir(temporalPath), os.ModePerm)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(r.config.SourcePath)
	if err != nil {
		return nil, err
	}
	attemptName := filepath.Join(filepath.Dir(stagingName), "."+uploadStagingName(video.Id.String())+"-"+uuid.NewString()+".tmp")
	uploadFile, err := root.OpenFile(attemptName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		// Finalization may remove an empty staging directory after MkdirAll.
		// Recreate it and retry once to close that narrow race.
		if mkdirErr := os.MkdirAll(filepath.Dir(temporalPath), os.ModePerm); mkdirErr != nil {
			_ = root.Close()
			return nil, mkdirErr
		}
		uploadFile, err = root.OpenFile(attemptName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	}
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return &UploadJobStream{
		JobStream:   &JobStream{file: uploadFile},
		root:        root,
		attemptName: attemptName,
		stagingName: stagingName,
		commitGuard: func(commit func() error) error {
			return r.repo.WithTransaction(ctx, func(ctx context.Context, tx repository.Repository) error {
				if err := tx.LockJob(ctx, jobID); err != nil {
					return err
				}
				current, err := tx.GetJob(ctx, jobID)
				if err != nil {
					return err
				}
				latest := current.Events.GetLatestPerNotificationType(model.JobNotification)
				if latest == nil || latest.Status != model.StartedNotificationStatus ||
					latest.WorkerName != workerName || latest.EventID != started.EventID {
					return ErrAssignmentExpired
				}
				return commit()
			})
		},
	}, nil
}

func (r *RuntimeScheduler) GetChecksum(ctx context.Context, uuid string) (string, error) {
	video, err := r.repo.GetJob(ctx, uuid)
	if err != nil {
		return "", err
	}
	filePath := filepath.Join(r.config.SourcePath, video.SourcePath)
	r.checksumMu.RLock()
	checksum := r.pathChecksumMap[filePath]
	r.checksumMu.RUnlock()
	if checksum == "" {
		return "", fmt.Errorf("%w: Checksum not found for %s", ErrorJobNotFound, filePath)
	}
	return checksum, nil
}

func (r *RuntimeScheduler) stop() {

}

func (r *RuntimeScheduler) progressJobMaintenance(ctx context.Context) error {
	progressJobs, err := r.repo.GetAllProgressJobs(ctx)
	if err != nil {
		return err
	}
	for _, progressJob := range progressJobs {
		if time.Since(progressJob.EventTime) > time.Hour*24 {
			if err = r.repo.DeleteProgressJob(ctx, progressJob.ProgressID, progressJob.NotificationType); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *RuntimeScheduler) jobMaintenance(ctx context.Context) error {
	if err := r.queuedJobMaintenance(ctx); err != nil {
		return err
	}
	if err := r.failedJobMaintenance(ctx, time.Now()); err != nil {
		return err
	}
	return r.assignedJobMaintenance(ctx)
}

func (r *RuntimeScheduler) queuedJobMaintenance(ctx context.Context) error {
	queuedJobs, err := r.repo.GetJobsByStatus(ctx, model.JobNotification, model.QueuedNotificationStatus)
	if err != nil {
		return err
	}
	for _, job := range queuedJobs {
		sourcePath := filepath.Join(r.config.SourcePath, job.SourcePath)
		// Check if source file exists
		_, err = os.Stat(sourcePath)
		if os.IsNotExist(err) {
			newEvent := job.AddEventComplete(model.JobNotification, model.FailedNotificationStatus, "job source file not found")
			if err = r.repo.AddNewTaskEvent(ctx, newEvent); err != nil {
				return err
			}
			continue
		}
	}
	return nil
}

func (r *RuntimeScheduler) failedJobMaintenance(ctx context.Context, now time.Time) error {
	maxRetries := r.config.FailedJobMaxRetries
	if maxRetries == 0 {
		return nil
	}

	failedJobs, err := r.repo.GetJobsByStatus(ctx, model.JobNotification, model.FailedNotificationStatus)
	if err != nil {
		return err
	}
	for _, failedJob := range failedJobs {
		if _, cause := failedJobRetry(failedJob, maxRetries, now); cause == "" {
			continue
		}
		if err := r.queueFailedJobRetry(ctx, failedJob.Id.String(), maxRetries, now); err != nil {
			return fmt.Errorf("requeue failed job %s: %w", failedJob.Id, err)
		}
	}
	return nil
}

func (r *RuntimeScheduler) queueFailedJobRetry(ctx context.Context, id string, maxRetries int, now time.Time) error {
	return r.repo.WithTransaction(ctx, func(ctx context.Context, tx repository.Repository) error {
		if err := tx.LockJob(ctx, id); err != nil {
			if errors.Is(err, repository.ErrElementNotFound) {
				return nil
			}
			return err
		}
		job, err := tx.GetJob(ctx, id)
		if err != nil {
			return err
		}
		retry, cause := failedJobRetry(job, maxRetries, now)
		if cause == "" {
			return nil
		}
		message := fmt.Sprintf("Automatic retry %d/%d after %s", retry, maxRetries, cause)
		return tx.AddNewTaskEvent(ctx, job.AddEventComplete(model.JobNotification, model.QueuedNotificationStatus, message))
	})
}

func failedJobRetry(job *model.Job, maxRetries int, now time.Time) (retry int, cause string) {
	latest := job.Events.GetLatestPerNotificationType(model.JobNotification)
	if latest == nil || latest.Status != model.FailedNotificationStatus {
		return 0, ""
	}
	retry = len(job.Events.FilterBy(model.JobNotification, model.FailedNotificationStatus))
	if retry > maxRetries || now.Before(latest.EventTime.Add(failedJobRetryDelay(retry))) {
		return 0, ""
	}
	return retry, classifyFailureMessage(latest.Message)
}

func failedJobRetryDelay(failures int) time.Duration {
	const maxDelay = time.Hour
	delay := 5 * time.Minute
	for i := 1; i < failures && delay < maxDelay; i++ {
		delay = min(delay*2, maxDelay)
	}
	return delay
}

func (r *RuntimeScheduler) assignedJobMaintenance(ctx context.Context) error {
	taskEvents, err := r.repo.GetTimeoutJobs(ctx, r.config.JobTimeout)
	if err != nil {
		return err
	}
	for _, taskEvent := range taskEvents {
		if taskEvent.IsAssigned() {
			log.Infof("Rescheduling %s after job timeout", taskEvent.JobId.String())
			job, err := r.repo.GetJob(ctx, taskEvent.JobId.String())
			if err != nil {
				return err
			}
			jobRequest := &model.JobRequest{
				SourcePath:    job.SourcePath,
				TargetPath:    job.TargetPath,
				ForceAssigned: true,
			}
			_, err = r.scheduleJobRequest(ctx, jobRequest)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *RuntimeScheduler) updateJobByRequest(job *model.Job, jobRequest *model.JobRequest) ([]*model.TaskEventType, error) {
	var eventsToAdd []*model.TaskEventType
	lastEvent := job.Events.GetLatestPerNotificationType(model.JobNotification)
	if lastEvent == nil {
		return nil, fmt.Errorf("job %s has no recorded job status", job.Id)
	}
	status := lastEvent.Status

	switch {
	case jobRequest.ForceAssigned && (status == model.AssignedNotificationStatus || status == model.StartedNotificationStatus):
		eventsToAdd = append(eventsToAdd, job.AddEvent(model.JobNotification, model.CanceledNotificationStatus))
		eventsToAdd = append(eventsToAdd, job.AddEvent(model.JobNotification, model.QueuedNotificationStatus))

	case jobRequest.ForceCompleted && status == model.CompletedNotificationStatus,
		jobRequest.ForceFailed && status == model.FailedNotificationStatus,
		jobRequest.ForceCanceled && status == model.CanceledNotificationStatus:
		requeueEvent := job.AddEvent(model.JobNotification, model.QueuedNotificationStatus)
		eventsToAdd = append(eventsToAdd, requeueEvent)
	default:
		return nil, fmt.Errorf("%s (%s) job is in %s state by %s, can not be rescheduled", job.Id.String(), jobRequest.SourcePath, lastEvent.Status, lastEvent.WorkerName)
	}
	return eventsToAdd, nil
}

func classifyFailureMessage(message string) string {
	message = strings.ToLower(message)
	// Causal input failures take precedence over incidental probe warnings and
	// transient-looking text elsewhere in FFmpeg's complete diagnostic output.
	for _, permanent := range []string{
		"job not found", "runtime error:", "download code 404", "dowload code 404",
		"repeated incomplete source downloads", "repeated source download verification failures",
		"source file size ", "source file duration ", "source video duration ",
		"subtitle codec eia_608", "invalid color configuration", "identity matrix",
		"invalid data found when processing input", "could not parse subtitles",
		"invalid converted subtitle", "no items converted", "with 0 items",
		"probably corrupt input", "scale/rate is 0/0 which is invalid",
	} {
		if strings.Contains(message, permanent) {
			return ""
		}
	}
	// A stream listing, an unsupported-codec warning or FFmpeg's generic
	// encoder-parameter hint does not establish a recoverable cause.
	for _, transient := range []struct {
		cause    string
		patterns []string
	}{
		{"memory allocation failure", []string{
			"cannot allocate memory", "allocate memory failed", "failed to allocate output packet",
			"out of memory", "cuda_error_out_of_memory",
		}},
		{"stalled encode", []string{"ffmpeg made no video progress for 15 minutes on two attempts"}},
		{"insufficient disk space", []string{"disk quota exceeded", "no space left on device"}},
		{"source download failure", []string{"download code 500", "dowload code 500", "checksum error on download source"}},
		{"process termination", []string{"received signal 15"}},
		{"network failure", []string{
			"no such host", "server misbehaving", "i/o timeout",
			"connection failed because connected host has failed to respond",
			"connection refused", "connection reset by peer", "connection timed out",
		}},
	} {
		for _, pattern := range transient.patterns {
			if strings.Contains(message, pattern) {
				return transient.cause
			}
		}
	}
	return ""
}

func formatTargetName(path string) string {
	p := videoCodecNameEx.ReplaceAllString(path, `${1}x265${3}`)
	p = ac3ex.ReplaceAllString(p, "AAC")
	extension := filepath.Ext(p)
	p = strings.Replace(p, extension, ".mkv", 1)

	return p
}

var ErrInvalidWorkerSettings = errors.New("invalid worker settings")
