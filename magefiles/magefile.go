// Package main provides the Mage build targets for TranscoderD.
// All build, test, and lint operations run inside Dagger containers for
// reproducibility and content-addressed caching. Mage is the CLI orchestrator.
//
// Usage:
//
//	mage build:all       # Build server + worker + frontend Go binaries
//	mage test:unit       # Run unit tests with coverage
//	mage test:e2e        # Run end-to-end tests
//	mage lint:check      # Run golangci-lint
//	mage docker:all      # Build Docker images via Dagger
//	mage publish:all     # Build and push all Docker images
//	mage -l              # List all targets
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"dagger.io/dagger"
	"github.com/magefile/mage/mg"
)

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

var (
	imageName           = envOrDefault("IMAGE_NAME", "ghcr.io/segator/transcoderd")
	ffmpegBuilderTag    = envOrDefault("FFMPEG_BUILDER_TAG", "builder-ffmpeg-9.0.2-av1-svt-4.3.0")
	pgsBuilderTag       = envOrDefault("PGS_BUILDER_TAG", "builder-pgs")
	githubCLIVersion    = "2.103.0"
	projectVersion      = ""
	gitCommitSHA        = ""
	gitBranchName       = ""
	buildDate           = ""
	imageVersionAliases []string
)

// Shared by Linux and Windows OCR distributions.
const (
	tessdataVersion = "ced78752cc61322fb554c280d13360b35b8684e4"
	pgstosrtVersion = "ef11919491b5c98f9dcdaf13d721596e60efb7ed"
)

const e2eServerConfig = `server:
  database:
    host: postgres
    port: 5432
    user: test
    password: test
    scheme: transcoderd_e2e
    driver: postgres
  scheduler:
    sourcePath: /source
    deleteOnComplete: false
    minFileSize: 100
    scheduleTime: 5s
    jobTimeout: 10m
web:
  token: e2e-test-token
  port: 8080
`

func init() {
	projectVersion = envOrDefault("PROJECT_VERSION", readVersionFile()+"-dev")
	gitCommitSHA = gitOutput("rev-parse", "--short", "HEAD")
	gitBranchName = sanitizeBranch(gitOutput("rev-parse", "--abbrev-ref", "HEAD"))
	buildDate = sourceDate()
	imageVersionAliases = parseImageVersionAliases(os.Getenv("IMAGE_VERSION_ALIASES"))
}

// sourceDate keeps build metadata stable for identical source revisions so
// Dagger can reuse compiled binaries across repeated invocations.
func sourceDate() string {
	if date := os.Getenv("BUILD_DATE"); date != "" {
		return date
	}
	date := gitOutput("show", "-s", "--format=%cI", "HEAD")
	if parsed, err := time.Parse(time.RFC3339, date); err == nil {
		return parsed.UTC().Format("2006-01-02T15:04:05Z")
	}
	return "0000-00-00T00:00:00Z"
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func readVersionFile() string {
	b, err := os.ReadFile(filepath.Join(projectRoot(), "version.txt"))
	if err != nil {
		return "0.0.0"
	}
	return strings.TrimSpace(string(b))
}

func projectRoot() string {
	dir, _ := os.Getwd()
	if filepath.Base(dir) == "magefiles" {
		return filepath.Dir(dir)
	}
	return dir
}

func gitOutput(args ...string) string {
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func sanitizeBranch(branch string) string {
	replacer := strings.NewReplacer("/", "-", " ", "-")
	return replacer.Replace(branch)
}

func ldflags(appName string) string {
	return fmt.Sprintf(
		"-X main.ApplicationName=%s -X transcoder/version.Version=%s -X transcoder/version.Commit=%s -X transcoder/version.Date=%s",
		appName, projectVersion, gitCommitSHA, buildDate,
	)
}

func runCmd(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = projectRoot()
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	return cmd.Run()
}

// ---------------------------------------------------------------------------
// Dagger helpers
// ---------------------------------------------------------------------------

func daggerClient(ctx context.Context) (*dagger.Client, error) {
	opts := []dagger.ClientOpt{}
	if os.Getenv("DAGGER_LOG") != "0" {
		opts = append(opts, dagger.WithLogOutput(os.Stderr))
	}
	return dagger.Connect(ctx, opts...)
}

func projectSource(client *dagger.Client) *dagger.Directory {
	return client.Host().Directory(projectRoot(), dagger.HostDirectoryOpts{
		Exclude: []string{
			".git", ".github", ".agents", "build", "dist", "magefiles",
			"docs", "openspec", "scripts", "windows", "AGENTS.md", "README*", "CHANGELOG*",
		},
	})
}

func goContainer(client *dagger.Client, src *dagger.Directory) *dagger.Container {
	return goContainerBase(client).
		WithDirectory("/src", src).
		WithWorkdir("/src")
}

func goContainerBase(client *dagger.Client) *dagger.Container {
	return client.Container().
		From("golang:1.26.10-trixie").
		WithMountedCache("/root/.cache/go-build", client.CacheVolume("go-build"), dagger.ContainerWithMountedCacheOpts{Sharing: dagger.CacheSharingModeShared}).
		WithMountedCache("/go/pkg/mod", client.CacheVolume("go-mod"), dagger.ContainerWithMountedCacheOpts{Sharing: dagger.CacheSharingModeShared}).
		WithEnvVariable("CGO_ENABLED", "0")
}

func lintContainer(client *dagger.Client, src *dagger.Directory) *dagger.Container {
	return client.Container().
		From("golang:1.26-bookworm").
		WithMountedCache("/root/.cache/go-build", client.CacheVolume("go-build")).
		WithMountedCache("/go/pkg/mod", client.CacheVolume("go-mod")).
		WithMountedCache("/root/.cache/golangci-lint", client.CacheVolume("golangci-lint")).
		WithExec([]string{
			"sh", "-c",
			"curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/v2.11.4/install.sh | sh -s -- -b /usr/local/bin v2.11.4",
		}).
		WithDirectory("/src", src).
		WithWorkdir("/src")
}

func runGoTest(ctx context.Context, args []string) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	src := projectSource(client)
	_, err = goContainer(client, src).WithExec(args).Sync(ctx)
	return err
}

// ---------------------------------------------------------------------------
// Build namespace
// ---------------------------------------------------------------------------

// Build contains targets for compiling Go binaries.
type Build mg.Namespace

// All builds server, worker and frontend Go binaries into dist/ via Dagger.
func (Build) All(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	src := projectSource(client)
	for _, component := range []string{"server", "worker", "frontend"} {
		if err := buildBinaryWith(ctx, client, src, component); err != nil {
			return err
		}
	}
	return nil
}

// Server builds the server binary into dist/transcoderd-server via Dagger.
func (Build) Server(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()
	return buildBinaryWith(ctx, client, projectSource(client), "server")
}

// Frontend builds the independent frontend binary.
func (Build) Frontend(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()
	return buildBinaryWith(ctx, client, projectSource(client), "frontend")
}

// Worker builds the worker binary into dist/transcoderd-worker via Dagger.
func (Build) Worker(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()
	return buildBinaryWith(ctx, client, projectSource(client), "worker")
}

func buildBinaryWith(ctx context.Context, client *dagger.Client, src *dagger.Directory, component string) error {
	output := filepath.Join(projectRoot(), "dist", "transcoderd-"+component)
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return err
	}

	_, err := applicationBinary(client, src, component, runtime.GOOS, runtime.GOARCH).Export(ctx, output)
	if err != nil {
		return fmt.Errorf("build %s: %w", component, err)
	}
	fmt.Printf("Built %s\n", output)
	return nil
}

func applicationBinary(client *dagger.Client, src *dagger.Directory, component, goos, arch string) *dagger.File {
	name := "transcoderd-" + component
	return goContainer(client, src).
		WithEnvVariable("GOOS", goos).
		WithEnvVariable("GOARCH", arch).
		WithExec([]string{"go", "build", "-ldflags", ldflags(name), "-o", "/output/" + name, "./" + component + "/main.go"}).
		File("/output/" + name)
}

// ---------------------------------------------------------------------------
// Test namespace
// ---------------------------------------------------------------------------

// Test contains targets for running tests.
type Test mg.Namespace

// Unit runs unit tests with coverage via Dagger.
func (Test) Unit(ctx context.Context) error {
	return runGoTest(ctx, []string{"go", "test", "-v",
		"-coverprofile=/tmp/coverage.out", "-covermode=atomic", "./..."})
}

// Race runs unit tests with race detector via Dagger.
func (Test) Race(ctx context.Context) error {
	return runGoTest(ctx, []string{"go", "test", "-v", "-race",
		"-coverprofile=/tmp/coverage.out", "-covermode=atomic", "./..."})
}

// Short runs unit tests in short mode via Dagger.
func (Test) Short(ctx context.Context) error {
	return runGoTest(ctx, []string{"go", "test", "-v", "-short", "./..."})
}

// Av1Lab runs the AV1 benchmark utility tests in a pinned Python container.
func (Test) Av1lab(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	_, err = client.Container().
		From("python:3.13.7-slim-trixie").
		WithDirectory("/src/scripts", client.Host().Directory(filepath.Join(projectRoot(), "scripts"))).
		WithWorkdir("/src").
		WithExec([]string{"python", "-m", "unittest", "discover", "-s", "scripts", "-p", "test_*.py", "-v"}).
		Sync(ctx)
	return err
}

// Integration runs integration tests via Dagger with Postgres as a Dagger Service.
func (Test) Integration(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	src := projectSource(client)

	postgresSvc := client.Container().
		From("postgres:16-alpine").
		WithEnvVariable("POSTGRES_DB", "transcoderd_test").
		WithEnvVariable("POSTGRES_USER", "test").
		WithEnvVariable("POSTGRES_PASSWORD", "test").
		WithExposedPort(5432).
		AsService()

	_, err = goContainer(client, src).
		WithServiceBinding("postgres", postgresSvc).
		WithEnvVariable("INTEGRATION_PG_HOST", "postgres").
		WithEnvVariable("INTEGRATION_PG_PORT", "5432").
		WithEnvVariable("INTEGRATION_PG_USER", "test").
		WithEnvVariable("INTEGRATION_PG_PASSWORD", "test").
		WithEnvVariable("INTEGRATION_PG_DATABASE", "transcoderd_test").
		WithExec([]string{
			"go", "test", "-tags=integration", "-v", "-timeout", "5m",
			"-run", "TestServerWorkerIntegration", "./integration/...",
		}).
		WithExec([]string{
			"go", "test", "-tags=integration", "-v", "-timeout", "5m",
			"-run", "TestConcurrentFailedJobRetryPostgres", "./server/scheduler",
		}).
		Sync(ctx)
	return err
}

// E2e runs the full end-to-end test using Dagger Services.
// PostgreSQL runs as a Dagger service; the test runner starts the server and
// worker together so the HTTP flow is covered without a service readiness
// probe between the server and worker containers.
func (Test) E2e(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	src := projectSource(client)
	fixtureFile := client.Host().File(
		filepath.Join(projectRoot(), "integration", "testdata", "e2e_fixture.mkv"),
	)

	// 1. Postgres service
	postgresSvc := client.Container().
		From("postgres:16-alpine").
		WithEnvVariable("POSTGRES_DB", "transcoderd_e2e").
		WithEnvVariable("POSTGRES_USER", "test").
		WithEnvVariable("POSTGRES_PASSWORD", "test").
		WithExposedPort(5432).
		AsService()

	serverBinary := applicationBinary(client, src, "server", "linux", "amd64")
	workerBinary := applicationBinary(client, src, "worker", "linux", "amd64")

	ffmpegBins := ffmpegBuilderImage(client)
	pgsBins := pgsBuilderImage(client)

	// Test runner. PostgreSQL is a service binding; server and worker are local
	// background processes so readiness is checked with a real HTTP request.
	// Keep OS provisioning independent of the application source so a code
	// change does not invalidate the cached package installation layers.
	runner := goContainerBase(client).
		WithExec([]string{"apt-get", "update"}).
		WithExec([]string{"apt-get", "install", "-y", "--no-install-recommends", "ca-certificates", "mkvtoolnix", "libva-drm2", "libtesseract-dev", "wget", "curl"}).
		WithExec([]string{"update-ca-certificates"}).
		WithExec([]string{"sh", "-c", "curl -ksSL https://dot.net/v1/dotnet-install.sh -o /tmp/dotnet-install.sh && chmod +x /tmp/dotnet-install.sh && /tmp/dotnet-install.sh --channel 8.0 --runtime dotnet --install-dir /usr/share/dotnet && ln -sf /usr/share/dotnet/dotnet /usr/bin/dotnet && rm /tmp/dotnet-install.sh"})

	out, err := runner.
		WithDirectory("/src", src).
		WithWorkdir("/src").
		WithFile("/usr/bin/ffmpeg", ffmpegBins.File("/app/ffmpeg-build-script/workspace/bin/ffmpeg")).
		WithFile("/usr/bin/ffprobe", ffmpegBins.File("/app/ffmpeg-build-script/workspace/bin/ffprobe")).
		WithDirectory("/app/tessdata", pgsBins.Directory("/src/tessdata")).
		WithDirectory("/app", pgsBins.Directory("/src/PgsToSrt/out")).
		WithFile("/app/transcoderd-server", serverBinary).
		WithFile("/app/transcoderd-worker", workerBinary).
		WithServiceBinding("postgres", postgresSvc).
		WithNewFile("/etc/transcoderd/config.yml", e2eServerConfig).
		WithFile("/source/e2e_fixture.mkv", fixtureFile).
		WithEnvVariable("E2E_SERVER_URL", "http://127.0.0.1:8080").
		WithEnvVariable("E2E_TOKEN", "e2e-test-token").
		WithEnvVariable("E2E_SOURCE_PATH", "e2e_fixture.mkv").
		WithEnvVariable("CACHE_BUSTER", time.Now().String()).
		WithExec([]string{
			"sh", "-c",
			"/app/transcoderd-server --noUpdates > /tmp/server.log 2>&1 & " +
				"server_pid=$!; ready=0; for attempt in $(seq 1 60); do " +
				"if curl --silent --show-error --fail --output /dev/null " +
				"-H 'Authorization: Bearer e2e-test-token' -H 'workerName: e2e-readiness' " +
				"http://127.0.0.1:8080/api/v1/job/request; then ready=1; break; fi; sleep 1; done; " +
				"if [ \"$ready\" -ne 1 ]; then echo 'server did not become ready' >&2; cat /tmp/server.log; kill \"$server_pid\" 2>/dev/null || true; exit 1; fi; " +
				"(cd /app && /app/transcoderd-worker" +
				" --noUpdates" +
				" --web.token e2e-test-token" +
				" --web.domain http://127.0.0.1:8080" +
				" --worker.name e2e-worker" +
				" --worker.ffmpegConfig.videoPreset 4" +
				" --worker.ffmpegConfig.videoCRF 35" +
				" --worker.ffmpegConfig.videoCodec libsvtav1" +
				" --worker.ffmpegConfig.audioCodec libfdk_aac" +
				" --worker.verifyDeltaTime 5" +
				" --worker.threads 2" +
				" > /tmp/worker.log 2>&1) &" +
				" sleep 3 && echo '=== WORKER STARTUP ===' && cat /tmp/worker.log && echo '=== END WORKER STARTUP ===' &&" +
				" go test -tags=integration -v -timeout 7m -run TestE2E ./integration/... 2>&1; EXIT=$?;" +
				" echo '=== SERVER LOG ==='; cat /tmp/server.log;" +
				" echo '=== WORKER LOG ==='; cat /tmp/worker.log;" +
				" kill \"$server_pid\" 2>/dev/null || true; exit $EXIT",
		}).
		Stdout(ctx)
	fmt.Println(out)
	return err
}

// All runs unit + integration tests via Dagger.
func (Test) All(ctx context.Context) error {
	t := Test{}
	if err := t.Unit(ctx); err != nil {
		return err
	}
	return t.Integration(ctx)
}

// ---------------------------------------------------------------------------
// Lint namespace
// ---------------------------------------------------------------------------

// Lint contains targets for code quality checks.
type Lint mg.Namespace

// Check runs golangci-lint via Dagger.
func (Lint) Check(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	src := projectSource(client)
	_, err = lintContainer(client, src).
		WithExec([]string{"golangci-lint", "run"}).
		Sync(ctx)
	return err
}

// Fix runs golangci-lint with auto-fix (local — modifies files in place).
func (Lint) Fix(ctx context.Context) error {
	return runCmd(ctx, "golangci-lint", "run", "--fix")
}

// Fmt formats Go code (local — modifies files in place).
func (Lint) Fmt(ctx context.Context) error {
	return runCmd(ctx, "go", "fmt", "./...")
}

// ---------------------------------------------------------------------------
// Docker namespace
// ---------------------------------------------------------------------------

// Docker contains targets for building container images locally.
type Docker mg.Namespace

// Check validates all image graphs without exporting media archives or loading
// Docker. Frontend checks also inspect a small multi-platform OCI index.
func (Docker) Check(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()
	src := projectSource(client)
	for _, component := range []string{"server", "worker", "frontend"} {
		images, err := applicationImages(ctx, client, src, component)
		if err != nil {
			return err
		}
		for _, image := range images {
			if _, err := image.Sync(ctx); err != nil {
				return fmt.Errorf("validate %s image: %w", component, err)
			}
		}
		if component == "frontend" {
			if err := checkFrontendImages(ctx, client, images); err != nil {
				return err
			}
		}
	}
	return nil
}

// All builds server, worker and frontend Docker images via Dagger.
func (Docker) All(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	src := projectSource(client)
	for _, component := range []string{"server", "worker", "frontend"} {
		if err := buildContainerImage(ctx, client, src, component); err != nil {
			return err
		}
	}
	return nil
}

// Server builds the server Docker image via Dagger.
func (Docker) Server(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()
	return buildContainerImage(ctx, client, projectSource(client), "server")
}

// Frontend builds the independent frontend image without media tools.
func (Docker) Frontend(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()
	return buildContainerImage(ctx, client, projectSource(client), "frontend")
}

// Worker builds the worker Docker image via Dagger.
func (Docker) Worker(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()
	return buildContainerImage(ctx, client, projectSource(client), "worker")
}

// Ffmpeg builds the FFmpeg builder image locally (~50min).
func (Docker) Ffmpeg(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	tarPath := filepath.Join(projectRoot(), "dist", "builder-ffmpeg.tar")
	if err := os.MkdirAll(filepath.Dir(tarPath), 0o755); err != nil {
		return err
	}
	_, err = buildFFmpegBuilderImage(client).
		AsTarball(dagger.ContainerAsTarballOpts{
			ForcedCompression: dagger.ImageLayerCompressionGzip,
		}).
		Export(ctx, tarPath)
	if err != nil {
		return fmt.Errorf("export builder-ffmpeg: %w", err)
	}
	fmt.Printf("Exported builder-ffmpeg → %s\n", tarPath)
	return nil
}

// Pgs builds the PGS builder image locally (~5min).
func (Docker) Pgs(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	tarPath := filepath.Join(projectRoot(), "dist", "builder-pgs.tar")
	if err := os.MkdirAll(filepath.Dir(tarPath), 0o755); err != nil {
		return err
	}
	_, err = buildPgsBuilderImage(client).
		AsTarball(dagger.ContainerAsTarballOpts{
			ForcedCompression: dagger.ImageLayerCompressionGzip,
		}).
		Export(ctx, tarPath)
	if err != nil {
		return fmt.Errorf("export builder-pgs: %w", err)
	}
	fmt.Printf("Exported builder-pgs → %s\n", tarPath)
	return nil
}

// ---------------------------------------------------------------------------
// Publish namespace
// ---------------------------------------------------------------------------

// Publish contains targets for pushing container images to the registry.
type Publish mg.Namespace

// All pushes all images (server, worker, frontend, ffmpeg builder, pgs builder).
func (Publish) All(ctx context.Context) error {
	p := Publish{}
	if err := p.Ffmpeg(ctx); err != nil {
		return err
	}
	if err := p.Pgs(ctx); err != nil {
		return err
	}
	return p.App(ctx)
}

// App pushes server, worker and frontend images via Dagger.
func (Publish) App(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	src := projectSource(client)
	secret, err := ghcrSecret(client)
	if err != nil {
		return err
	}
	for _, component := range []string{"server", "worker", "frontend"} {
		images, err := applicationImages(ctx, client, src, component)
		if err != nil {
			return err
		}
		for i, image := range images {
			images[i] = image.WithRegistryAuth("ghcr.io", os.Getenv("GHCR_USERNAME"), secret)
		}
		for _, tag := range imageTags(component) {
			addr, err := images[0].Publish(ctx, tag, dagger.ContainerPublishOpts{PlatformVariants: images[1:]})
			if err != nil {
				return fmt.Errorf("publish %s: %w", tag, err)
			}
			fmt.Printf("Published %s\n", addr)
		}
	}
	return nil
}

// Ffmpeg compiles FFmpeg from source and pushes the builder image (~50min).
func (Publish) Ffmpeg(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	secret, err := ghcrSecret(client)
	if err != nil {
		return err
	}
	addr, err := buildFFmpegBuilderImage(client).
		WithRegistryAuth("ghcr.io", os.Getenv("GHCR_USERNAME"), secret).
		Publish(ctx, imageName+":"+ffmpegBuilderTag)
	if err != nil {
		return fmt.Errorf("publish builder-ffmpeg: %w", err)
	}
	fmt.Printf("Published %s\n", addr)
	return nil
}

// Pgs builds PgsToSrt + tessdata and pushes the builder image (~5min).
func (Publish) Pgs(ctx context.Context) error {
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	secret, err := ghcrSecret(client)
	if err != nil {
		return err
	}
	addr, err := buildPgsBuilderImage(client).
		WithRegistryAuth("ghcr.io", os.Getenv("GHCR_USERNAME"), secret).
		Publish(ctx, imageName+":"+pgsBuilderTag)
	if err != nil {
		return fmt.Errorf("publish builder-pgs: %w", err)
	}
	fmt.Printf("Published %s\n", addr)
	return nil
}

func ghcrSecret(client *dagger.Client) (*dagger.Secret, error) {
	username := os.Getenv("GHCR_USERNAME")
	if username == "" {
		return nil, fmt.Errorf("GHCR_USERNAME is required to publish images")
	}
	token := os.Getenv("GHCR_TOKEN")
	if token == "" {
		return nil, fmt.Errorf("GHCR_TOKEN is required to publish images")
	}
	return client.SetSecret("ghcr-token", token), nil
}

// Release contains targets for publishing GitHub release assets.
type Release mg.Namespace

// Upload publishes Linux artifacts. Windows payloads and signed metadata belong
// exclusively to the native-validation job, even when dist contains both OSes.
func (Release) Upload(ctx context.Context) error {
	token := os.Getenv("GH_TOKEN")
	if token == "" {
		return fmt.Errorf("GH_TOKEN is required to upload release assets")
	}
	tag := os.Getenv("RELEASE_TAG")
	if tag == "" {
		return fmt.Errorf("RELEASE_TAG is required to upload release assets")
	}

	distPath := filepath.Join(projectRoot(), "dist")
	entries, err := os.ReadDir(distPath)
	if err != nil {
		return fmt.Errorf("read release assets: %w", err)
	}
	args := []string{"gh", "release", "upload", tag}
	var assets []string
	for _, entry := range entries {
		if !entry.IsDir() && isLinuxReleaseAsset(entry.Name()) {
			args = append(args, "/dist/"+entry.Name())
			assets = append(assets, entry.Name())
		}
	}
	if len(args) == 4 {
		return fmt.Errorf("no release assets found in %s", distPath)
	}
	args = append(args, "--clobber")

	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	_, err = releaseTools(client).
		WithDirectory("/dist", client.Host().Directory(distPath, dagger.HostDirectoryOpts{Include: assets})).
		WithEnvVariable("GH_REPO", "segator/transcoderd").
		WithSecretVariable("GH_TOKEN", client.SetSecret("github-token", token)).
		WithExec(args).
		Sync(ctx)
	if err != nil {
		return fmt.Errorf("upload release assets: %w", err)
	}
	return nil
}

// LinuxAssets publishes binaries and OCI archives without exporting them to
// the runner or loading its Docker daemon.
func (Release) LinuxAssets(ctx context.Context) error {
	token, tag := os.Getenv("GH_TOKEN"), os.Getenv("RELEASE_TAG")
	if token == "" || tag == "" {
		return fmt.Errorf("GH_TOKEN and RELEASE_TAG are required to upload Linux assets")
	}
	client, err := daggerClient(ctx)
	if err != nil {
		return fmt.Errorf("dagger connect: %w", err)
	}
	defer client.Close()

	src := projectSource(client)
	assets := client.Directory()
	args := []string{"gh", "release", "upload", tag, "--clobber"}
	for _, component := range []string{"server", "worker", "frontend"} {
		images, err := applicationImages(ctx, client, src, component)
		if err != nil {
			return err
		}
		archiveName := component + "-image.tar"
		binaryName := "transcoderd-" + component
		assets = assets.
			WithFile(archiveName, applicationImageArchive(images)).
			WithFile(binaryName, applicationBinary(client, src, component, "linux", "amd64"))
		args = append(args, "/dist/"+archiveName, "/dist/"+binaryName)
	}
	_, err = releaseTools(client).
		WithMountedDirectory("/dist", assets).
		WithEnvVariable("GH_REPO", "segator/transcoderd").
		WithEnvVariable("RELEASE_UPLOAD_RUN", time.Now().UTC().Format(time.RFC3339Nano)).
		WithSecretVariable("GH_TOKEN", client.SetSecret("github-token", token)).
		WithExec(args).
		Sync(ctx)
	if err != nil {
		return fmt.Errorf("upload Linux release assets: %w", err)
	}
	return nil
}

func isLinuxReleaseAsset(name string) bool {
	switch name {
	case "transcoderd-server", "transcoderd-worker", "transcoderd-frontend",
		"server-image.tar", "worker-image.tar", "frontend-image.tar":
		return true
	default:
		return false
	}
}

// ---------------------------------------------------------------------------
// Dagger container build internals
// ---------------------------------------------------------------------------

func buildContainerImage(ctx context.Context, client *dagger.Client, src *dagger.Directory, component string) error {
	images, err := applicationImages(ctx, client, src, component)
	if err != nil {
		return err
	}

	tarPath := filepath.Join(projectRoot(), "dist", component+"-image.tar")
	_, err = applicationImageArchive(images).Export(ctx, tarPath)
	if err != nil {
		return fmt.Errorf("export %s: %w", component, err)
	}
	fmt.Printf("Exported %s image → %s\n", component, tarPath)
	localImage := images[0]
	if component == "frontend" && runtime.GOARCH == "arm64" {
		localImage = images[1]
	}

	for _, tag := range imageTags(component) {
		if err := localImage.ExportImage(ctx, tag); err != nil {
			fmt.Printf("Warning: local image load failed; OCI archive is available at %s: %v\n", tarPath, err)
		}
	}
	return nil
}

func applicationImageArchive(images []*dagger.Container) *dagger.File {
	return images[0].AsTarball(dagger.ContainerAsTarballOpts{
		PlatformVariants: images[1:], ForcedCompression: dagger.ImageLayerCompressionGzip,
	})
}

func containerImage(ctx context.Context, client *dagger.Client, src *dagger.Directory, component string) (*dagger.Container, error) {
	if component == "frontend" {
		return frontendImage(client, src, frontendPlatforms[0]), nil
	}
	goBinary := applicationBinary(client, src, component, "linux", "amd64")

	ffmpegBins := ffmpegBuilderImage(client)

	base := client.Container().
		From("debian:trixie-20241223-slim").
		WithExec([]string{"apt-get", "update"}).
		WithExec([]string{
			"apt-get", "install", "-y", "--no-install-recommends",
			"ca-certificates", "mkvtoolnix", "libva-drm2", "wget",
		}).
		WithExec([]string{"rm", "-rf", "/var/lib/apt/lists/*"}).
		WithFile("/usr/bin/ffmpeg", ffmpegBins.File("/app/ffmpeg-build-script/workspace/bin/ffmpeg")).
		WithFile("/usr/bin/ffprobe", ffmpegBins.File("/app/ffmpeg-build-script/workspace/bin/ffprobe")).
		WithFile("/usr/bin/ffplay", ffmpegBins.File("/app/ffmpeg-build-script/workspace/bin/ffplay"))

	switch component {
	case "server":
		return base.
			WithFile("/app/transcoderd-server", goBinary).
			WithEntrypoint([]string{"/app/transcoderd-server"}), nil

	case "worker":
		pgsBins := pgsBuilderImage(client)

		return base.
			WithDirectory("/app/tessdata", pgsBins.Directory("/src/tessdata")).
			WithDirectory("/app", pgsBins.Directory("/src/PgsToSrt/out")).
			WithWorkdir("/app").
			WithExec([]string{"apt-get", "update"}).
			WithExec([]string{
				"apt-get", "install", "-y", "libtesseract-dev",
			}).
			WithExec([]string{"apt-get", "clean"}).
			WithExec([]string{"rm", "-rf", "/var/lib/apt/lists/*"}).
			WithExec([]string{
				"bash", "-c",
				"wget https://dot.net/v1/dotnet-install.sh -O /tmp/dotnet-install.sh && " +
					"chmod +x /tmp/dotnet-install.sh && " +
					"/tmp/dotnet-install.sh --channel 8.0 --runtime dotnet --install-dir /usr/share/dotnet && " +
					"ln -sf /usr/share/dotnet/dotnet /usr/bin/dotnet && " +
					"rm /tmp/dotnet-install.sh",
			}).
			WithFile("/app/transcoderd-worker", goBinary).
			WithEntrypoint([]string{"/app/transcoderd-worker"}), nil

	default:
		return nil, fmt.Errorf("unknown component: %s", component)
	}
}

// ffmpegBuilderImage uses Dagger's content-addressed build graph. The Engine
// reuses the compiled builder when its inputs are unchanged and rebuilds it
// automatically when the graph changes.
func ffmpegBuilderImage(client *dagger.Client) *dagger.Container {
	return buildFFmpegBuilderImage(client)
}

// buildFFmpegBuilderImage builds the same FFmpeg toolchain as the published image.
// Base: CUDA 13.3.1 on Ubuntu 24.04 with FFmpeg 9.0.2 (~50min).
func buildFFmpegBuilderImage(client *dagger.Client) *dagger.Container {
	return rebuildFFmpegSVT(client, "4.3.0")
}

// Retain the original graph as the shared dependency base and 4.2.0 rollback.
func buildFFmpegBaselineImage(client *dagger.Client) *dagger.Container {
	return client.Container().
		From("nvidia/cuda:13.3.1-devel-ubuntu24.04").
		WithEnvVariable("DEBIAN_FRONTEND", "noninteractive").
		WithExec([]string{
			"bash", "-c",
			"apt-get update && " +
				"apt-get -y --no-install-recommends install git build-essential curl ca-certificates libva-dev " +
				"python3 python-is-python3 ninja-build meson xz-utils file && " +
				"apt-get clean && rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/* /usr/share/doc/* && " +
				"update-ca-certificates",
		}).
		WithWorkdir("/app").
		WithExec([]string{
			"git", "clone", "--depth", "1", "--branch", "v9.0.10",
			"https://github.com/markus-perl/ffmpeg-build-script.git",
		}).
		WithWorkdir("/app/ffmpeg-build-script").
		WithExec([]string{
			"bash", "-c",
			"NUMJOBS=$(nproc); echo \"FFmpeg build parallel jobs: $NUMJOBS\"; export NUMJOBS; export CUDA_COMPUTE_CAPABILITY=75; export SKIPINSTALL=yes; ./build-ffmpeg --build --enable-gpl-and-non-free && " +
				"workspace/bin/ffmpeg -hide_banner -version | head -n 1 | grep -Fq 'ffmpeg version 9.0.2' && " +
				"workspace/bin/ffmpeg -hide_banner -encoders | grep -Eq ' libsvtav1 ' && " +
				"workspace/bin/ffmpeg -hide_banner -encoders | grep -Eq ' libaom-av1 ' && " +
				"workspace/bin/ffmpeg -hide_banner -encoders | grep -Eq ' av1_nvenc ' && " +
				"workspace/bin/ffmpeg -hide_banner -encoders | grep -Eq ' libx265 ' && " +
				"workspace/bin/ffmpeg -hide_banner -encoders | grep -Eq ' libfdk_aac ' && " +
				"rm -rf packages",
		})
}

// pgsBuilderImage uses Dagger's content-addressed build graph so the Engine
// reuses PGS/OCR outputs when the pinned inputs and build steps are unchanged.
func pgsBuilderImage(client *dagger.Client) *dagger.Container {
	return buildPgsBuilderImage(client)
}

// buildPgsBuilderImage builds the PGS tools and OCR data as a pure Dagger pipeline.
// Base: dotnet/sdk:8.0.419 with PgsToSrt + tessdata (~5min).
func buildPgsBuilderImage(client *dagger.Client) *dagger.Container {
	return client.Container().
		From("mcr.microsoft.com/dotnet/sdk:8.0.419").
		WithDirectory("/pgs-patches", client.Host().Directory(filepath.Join(projectRoot(), "pgs-patches"))).
		WithWorkdir("/src").
		WithExec([]string{
			"bash", "-c",
			"apt-get -y update && apt-get -y upgrade && " +
				"apt-get -y install automake ca-certificates g++ libtool libtesseract-dev " +
				"make pkg-config wget unzip patch libc6-dev && " +
				"apt-get clean && rm -rf /var/lib/apt/lists/*",
		}).
		WithExec([]string{
			"bash", "-c",
			fmt.Sprintf(
				"wget -O tessdata.zip 'https://github.com/tesseract-ocr/tessdata/archive/%s.zip' && "+
					"unzip tessdata.zip && rm tessdata.zip && "+
					"mv tessdata-%s tessdata",
				tessdataVersion, tessdataVersion,
			),
		}).
		WithExec([]string{
			"bash", "-c",
			fmt.Sprintf(
				"wget -O pgstosrt.zip 'https://github.com/Tentacule/PgsToSrt/archive/%s.zip' && "+
					"unzip pgstosrt.zip && rm pgstosrt.zip && "+
					"cd PgsToSrt-%s && patch -p1 < /pgs-patches/pgstosrt-bitmap-bounds.patch && "+
					"cd src && cp -r /pgs-patches/tests PgsToSrt.Tests && "+
					"dotnet test PgsToSrt.Tests/PgsToSrt.RegressionTests.csproj -c Release && "+
					"dotnet publish PgsToSrt/PgsToSrt.csproj -c Release -f net8.0 -o /src/PgsToSrt/out",
				pgstosrtVersion, pgstosrtVersion,
			),
		})
}

func imageTags(component string) []string {
	return imageTagsFor(imageName, component, projectVersion, gitBranchName, imageVersionAliases)
}

func parseImageVersionAliases(value string) []string {
	seen := make(map[string]struct{})
	var aliases []string
	for _, alias := range strings.Split(value, ",") {
		alias = strings.TrimSpace(alias)
		if alias == "" {
			continue
		}
		if _, exists := seen[alias]; exists {
			continue
		}
		seen[alias] = struct{}{}
		aliases = append(aliases, alias)
	}
	return aliases
}

func imageTagsFor(registry, component, version, branch string, aliases []string) []string {
	seen := make(map[string]struct{})
	var tags []string
	for _, suffix := range append([]string{version, branch}, aliases...) {
		suffix = strings.TrimSpace(suffix)
		if suffix == "" {
			continue
		}
		tag := fmt.Sprintf("%s:%s-%s", registry, component, suffix)
		if _, exists := seen[tag]; exists {
			continue
		}
		seen[tag] = struct{}{}
		tags = append(tags, tag)
	}
	return tags
}
