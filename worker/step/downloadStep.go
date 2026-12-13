package step

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"transcoder/model"
	"transcoder/worker/console"
	"transcoder/worker/ffmpeg"
	"transcoder/worker/job"
	"transcoder/worker/serverclient"

	"github.com/avast/retry-go"
	"github.com/google/uuid"
)

var errJobNotFound = errors.New("job Not found")
var errSourceDownloadIdleTimeout = errors.New("source download made no progress")
var errRepeatedIncompleteDownload = errors.New("repeated incomplete source downloads; check source storage, local storage, and network before retrying")
var errRepeatedVerificationFailure = errors.New("repeated source download verification failures; check source storage, local storage, and network before retrying")

const maxSourceDownloadFailures = 3
const sourceDownloadIdleTimeout = 2 * time.Minute

type sourceDownloadProgressReader struct {
	reader   io.Reader
	progress func()
}

func (r sourceDownloadProgressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.progress()
	}
	return n, err
}

func watchSourceDownloadProgress(cancel context.CancelCauseFunc, idleTimeout time.Duration) (func(), func()) {
	var lastProgress atomic.Int64
	lastProgress.Store(time.Now().UnixNano())
	stop := make(chan struct{})
	done := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, lastProgress.Load())) >= idleTimeout {
					cancel(errSourceDownloadIdleTimeout)
					return
				}
			}
		}
	}()

	markProgress := func() {
		lastProgress.Store(time.Now().UnixNano())
	}
	stopProgressWatchdog := func() {
		stopOnce.Do(func() {
			close(stop)
			<-done
		})
	}
	return markProgress, stopProgressWatchdog
}

type DownloadStepExecutor struct {
	workerName    string
	BaseDomainURL string
	retryDelay    time.Duration
}

func NewDownloadStepExecutor(workerName string, baseDomainUrl string, options ...ExecutorOption) *Executor {
	downloadStep := &DownloadStepExecutor{
		workerName:    workerName,
		BaseDomainURL: baseDomainUrl,
	}
	return NewStepExecutor(model.DownloadNotification, downloadStep.actions, options...)
}

func (d *DownloadStepExecutor) actions(jobContext *job.Context) []Action {
	return []Action{
		{
			Execute: func(ctx context.Context, stepTracker Tracker) error {
				videoData, err := d.download(ctx, stepTracker, jobContext)
				if err != nil {
					return err
				}
				jobContext.Source = videoData
				return nil
			},
			Id: jobContext.JobId.String(),
		},
	}

}

func (d *DownloadStepExecutor) download(ctx context.Context, tracker Tracker, jobContext *job.Context) (*job.VideoData, error) {
	videoData, err := d.downloadSource(ctx, tracker, jobContext)
	if err != nil {
		return nil, err
	}
	ffprobeData, err := ffmpeg.ExtractFFProbeData(ctx, videoData.FilePath)
	if err != nil {
		return nil, err
	}
	normalizedFFProbeData, err := ffmpeg.NormalizeFFProbeData(ffprobeData)
	if err != nil {
		return nil, err
	}
	videoData.FFProbeData = normalizedFFProbeData
	return videoData, nil
}

func (d *DownloadStepExecutor) downloadSource(ctx context.Context, tracker Tracker, jobContext *job.Context) (*job.VideoData, error) {
	var sourceFilePath string
	var sourceChecksum string
	var originalName string
	var fileSize int64
	logger := tracker.Logger()
	incompleteAttempts := 0
	verificationFailures := 0
	retryDelay := d.retryDelay
	if retryDelay <= 0 {
		retryDelay = 5 * time.Second
	}
	var err error
	for {
		err = retry.Do(func() error {
			tracker.UpdateValue(0)
			attemptCtx, cancelAttempt := context.WithCancelCause(ctx)
			defer cancelAttempt(nil)
			markProgress, stopProgressWatchdog := watchSourceDownloadProgress(cancelAttempt, sourceDownloadIdleTimeout)
			defer stopProgressWatchdog()

			req, err := http.NewRequestWithContext(attemptCtx, "GET", d.GetDownloadURL(jobContext.JobId), nil)
			if err != nil {
				return err
			}
			req.Header.Set("workerName", d.workerName)
			req.Header.Set("X-TranscoderD-Assignment", strconv.Itoa(jobContext.EventId))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				if errors.Is(context.Cause(attemptCtx), errSourceDownloadIdleTimeout) {
					return recordStalledSourceDownload(&incompleteAttempts)
				}
				return err
			}
			markProgress()
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusConflict && resp.Header.Get("X-TranscoderD-Error") == "assignment-expired" {
				return serverclient.ErrAssignmentExpired
			}
			if resp.StatusCode == http.StatusNotFound {
				return errJobNotFound
			}
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("not 200 respose in download code %d", resp.StatusCode)
			}
			contentLength, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
			tracker.SetTotal(contentLength)
			if err != nil {
				return err
			}
			contentDisposition := resp.Header.Get("Content-Disposition")
			_, params, err := mime.ParseMediaType(contentDisposition)
			if err != nil {
				return err
			}
			originalName = params["filename"]
			if originalName != "" {
				// Older servers encoded the entire filename with QueryEscape instead
				// of using the RFC-compliant filename* parameter.
				if !strings.Contains(strings.ToLower(contentDisposition), "filename*=") {
					originalName, err = url.QueryUnescape(originalName)
					if err != nil {
						return fmt.Errorf("decode downloaded filename: %w", err)
					}
				}
				originalName = filepath.Base(originalName)
			}
			if named, ok := tracker.(interface{ SetDisplayName(string) }); ok && originalName != "" {
				named.SetDisplayName(originalName)
			}

			sourceFilePath = filepath.Join(jobContext.WorkingDir, fmt.Sprintf("%s%s", jobContext.JobId.String(), filepath.Ext(params["filename"])))
			downloadFile, err := os.Create(sourceFilePath)
			if err != nil {
				return err
			}

			defer downloadFile.Close()

			reader := NewProgressTrackStream(tracker, resp.Body)
			fileSize, err = io.Copy(downloadFile, sourceDownloadProgressReader{reader: reader, progress: markProgress})
			stopProgressWatchdog()
			if errors.Is(context.Cause(attemptCtx), errSourceDownloadIdleTimeout) {
				return recordStalledSourceDownload(&incompleteAttempts)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				// A broken connection is ambiguous; it must not count as a
				// definitive unreadable-source failure.
				return err
			}
			if fileSize < contentLength {
				incompleteAttempts++
				if incompleteAttempts >= maxSourceDownloadFailures {
					return fmt.Errorf("%w: received %d of %d bytes on attempt %d: %v", errRepeatedIncompleteDownload, fileSize, contentLength, incompleteAttempts, err)
				}
				return fmt.Errorf("incomplete download: received %d of %d bytes: %v", fileSize, contentLength, err)
			}
			if err != nil {
				return err
			}
			if fileSize != contentLength {
				return fmt.Errorf("file size error on download source:%d downloaded:%d", contentLength, fileSize)
			}
			sourceChecksum = hex.EncodeToString(reader.SumSha())
			bodyString, err := d.getChecksum(ctx, jobContext, logger)
			if err == nil && sourceChecksum != bodyString {
				err = fmt.Errorf("checksum error on download source:%s downloaded:%s", bodyString, sourceChecksum)
			}
			if err != nil {
				verificationFailures++
				if verificationFailures >= maxSourceDownloadFailures {
					return fmt.Errorf("%w: %v", errRepeatedVerificationFailure, err)
				}
				return err
			}

			tracker.UpdateValue(contentLength)
			return nil
		}, retry.Delay(retryDelay),
			retry.Context(ctx),
			retry.DelayType(retry.FixedDelay),
			retry.Attempts(180), // 15 min
			retry.LastErrorOnly(true),
			retry.OnRetry(func(n uint, err error) {
				logger.Errorf("Error on downloading job %v", err)
			}),
			retry.RetryIf(func(err error) bool {
				return !errors.Is(err, context.Canceled) && !errors.Is(err, serverclient.ErrAssignmentExpired) && !errors.Is(err, errJobNotFound) && !errors.Is(err, errRepeatedIncompleteDownload) && !errors.Is(err, errRepeatedVerificationFailure)
			}))
		if err == nil || ctx.Err() != nil || errors.Is(err, serverclient.ErrAssignmentExpired) ||
			errors.Is(err, errJobNotFound) || errors.Is(err, errRepeatedIncompleteDownload) ||
			errors.Is(err, errRepeatedVerificationFailure) {
			break
		}
	}
	if err != nil {
		return nil, err
	}

	return &job.VideoData{
		FilePath:     sourceFilePath,
		OriginalName: originalName,
		Checksum:     sourceChecksum,
		Size:         fileSize,
	}, nil
}

func recordStalledSourceDownload(incompleteAttempts *int) error {
	(*incompleteAttempts)++
	if *incompleteAttempts >= maxSourceDownloadFailures {
		return fmt.Errorf("%w: no source data progress for %s on attempt %d", errRepeatedIncompleteDownload, sourceDownloadIdleTimeout, *incompleteAttempts)
	}
	return fmt.Errorf("%w after %s", errSourceDownloadIdleTimeout, sourceDownloadIdleTimeout)
}

func (d *DownloadStepExecutor) getChecksum(ctx context.Context, jobContext *job.Context, logger console.LeveledLogger) (string, error) {
	var bodyString string
	var err error
	delay := d.retryDelay
	if delay <= 0 {
		delay = 5 * time.Second
	}
	for {
		err = retry.Do(func() error {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.GetChecksumURL(jobContext.JobId), nil)
			if err != nil {
				return err
			}
			respsha256, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
			if err != nil {
				return err
			}
			defer respsha256.Body.Close()
			if respsha256.StatusCode != http.StatusOK {
				return fmt.Errorf("not 200 respose in sha265 code %d", respsha256.StatusCode)
			}

			bodyBytes, err := io.ReadAll(respsha256.Body)
			if err != nil {
				return err
			}
			bodyString = string(bodyBytes)
			return nil
		}, retry.Delay(delay),
			retry.Context(ctx),
			retry.Attempts(10),
			retry.LastErrorOnly(true),
			retry.OnRetry(func(n uint, err error) {
				logger.Errorf("error %v on calculate checksum of downloaded job", err)
			}),
			retry.RetryIf(func(err error) bool {
				return !errors.Is(err, context.Canceled)
			}))
		if err == nil || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return "", err
	}
	return bodyString, nil
}

func (d *DownloadStepExecutor) GetDownloadURL(id uuid.UUID) string {
	return fmt.Sprintf("%s%s?uuid=%s", d.BaseDomainURL, "/api/v1/download", id.String())
}

func (d *DownloadStepExecutor) GetChecksumURL(id uuid.UUID) string {
	return fmt.Sprintf("%s%s?uuid=%s", d.BaseDomainURL, "/api/v1/checksum", id.String())

}
