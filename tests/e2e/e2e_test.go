package e2e_test

import (
	"context"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/build"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	e2e "github.com/advisoreeu/pgdumps3-e2e"
)

var tests = []struct {
	name string
}{
	{"postgres:16-alpine"},
	{"postgres:17-alpine"},
	{"postgres:18-alpine"},
}

func TestMain(t *testing.T) {
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testE2E(t, tt.name)
		})
	}
}

func testE2E(t *testing.T, postgresImage string) {
	t.Helper()

	ctx := context.Background()

	newNetwork, err := network.New(ctx)
	require.NoError(t, err)

	testcontainers.CleanupNetwork(t, newNetwork)
	networkName := newNetwork.Name

	postgresSourceName := "postgres-source"
	postgresDestName := "postgres-dest"
	s3Name := "s3"
	s3Container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		Started: true,
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "chrislusf/seaweedfs:4.50",
			Cmd:          []string{"server", "-s3", "-dir=/data", "-ip.bind=0.0.0.0"},
			ExposedPorts: []string{"8333/tcp"},
			Networks:     []string{networkName},
			NetworkAliases: map[string][]string{
				networkName: {s3Name},
			},
			Env: map[string]string{
				"AWS_ACCESS_KEY_ID":     "s3admin",
				"AWS_SECRET_ACCESS_KEY": "s3secret",
			},
			WaitingFor: wait.ForAll(
				wait.ForLog("Start Seaweed S3 API Server"),
				wait.ForHTTP("/healthz").WithPort("8333/tcp"),
			).WithDeadline(60 * time.Second),
		},
	})
	testcontainers.CleanupContainer(t, s3Container)
	require.NoError(t, err)

	endpoint, err := s3Container.PortEndpoint(ctx, "8333/tcp", "")
	require.NoError(t, err)

	s3Client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4("s3admin", "s3secret", ""),
		Secure: false,
	})

	require.NoError(t, err)
	// Make a new bucket called testbucket.
	bucketName := "test-bucket"
	location := "us-east-1"

	err = s3Client.MakeBucket(ctx, bucketName, minio.MakeBucketOptions{Region: location})
	require.NoError(t, err)

	const dbName = "postgres"

	postgresSourceContainer, err := postgres.Run(ctx,
		postgresImage,
		postgres.WithInitScripts(filepath.Join("..", "postgres-initdb.d", "pgbench.sh")),
		postgres.WithDatabase(dbName),
		postgres.WithUsername(dbName),
		postgres.WithPassword(dbName),
		postgres.BasicWaitStrategies(),
		network.WithNetworkName([]string{postgresSourceName}, networkName),
	)
	testcontainers.CleanupContainer(t, postgresSourceContainer)
	require.NoError(t, err)

	dumperLogStrategy := wait.LogStrategy{
		Occurrence:   1,
		Log:          "Successfully uploaded backup to S3",
		PollInterval: 1 * time.Second,
	}

	dumper := testcontainers.GenericContainerRequest{
		Started: true,
		ContainerRequest: testcontainers.ContainerRequest{
			FromDockerfile: testcontainers.FromDockerfile{
				Context:   "../..",
				KeepImage: true,
				BuildOptionsModifier: func(ibo *build.ImageBuildOptions) {
					ibo.Version = build.BuilderBuildKit
				},
			},
			Env: map[string]string{
				"DB_HOST":              postgresSourceName,
				"DB_PORT":              "5432",
				"DB_NAME":              dbName,
				"DB_USER":              dbName,
				"DB_PASSWORD":          dbName,
				"S3_ENDPOINT":          fmt.Sprintf("http://%s:8333", s3Name),
				"S3_ACCESS_KEY_ID":     "s3admin",
				"S3_SECRET_ACCESS_KEY": "s3secret",
				"S3_REGION":            "us-east-1",
				"S3_BUCKET":            "test-bucket",
				"S3_PATH_PREFIX":       "backups",
				"S3_SSL":               "false",
				"CRON_SCHEDULE":        "* * * * *",
				"DUMP_INFIX":           "_dev",
				"LOG_LEVEL":            "debug",
				"TIME_ZONE":            "Europe/Berlin",
			},
			WaitingFor: dumperLogStrategy.WithStartupTimeout(70 * time.Second),
			Networks:   []string{networkName},
		},
	}

	dumperContainer, err := testcontainers.GenericContainer(ctx, dumper)

	testcontainers.CleanupContainer(t, dumperContainer)
	require.NoError(t, err)

	r, err := dumperContainer.Logs(ctx)
	require.NoError(t, err)

	key, err := e2e.ExtractBackupFilename(r, s3Name+":8333")
	require.NoError(t, err)

	// No more dumps from here on.
	require.NoError(t, dumperContainer.Terminate(ctx))

	before := listObjects(ctx, t, s3Client, bucketName)
	require.NotEmpty(t, before)

	runSQL(ctx, t, postgresSourceContainer, "create role reader login password 'reader'")

	failingDump := dumper
	failingDump.Env = maps.Clone(dumper.Env)
	failingDump.Env["DB_USER"] = "reader" // may not read the tables
	failingDump.Env["DB_PASSWORD"] = "reader"
	failingDump.Env["CRON_SCHEDULE"] = "@yearly"
	failingDump.Env["BACKUP_BEFORE_SHUTDOWN"] = "true"
	failingDump.WaitingFor = wait.ForLog("cron scheduler started")

	failingDumpContainer, err := testcontainers.GenericContainer(ctx, failingDump)
	testcontainers.CleanupContainer(t, failingDumpContainer)
	require.NoError(t, err)

	stopTimeout := time.Minute
	require.NoError(t, failingDumpContainer.Stop(ctx, &stopTimeout))
	require.Contains(t, readLogs(ctx, t, failingDumpContainer), "backup failed")
	require.Equal(t, before, listObjects(ctx, t, s3Client, bucketName), "a failed dump leaves a file behind")

	postgresDestContainer, err := postgres.Run(ctx,
		postgresImage,
		postgres.WithInitScripts(filepath.Join("..", "postgres-initdb.d", "pgbench.sh")),
		postgres.WithDatabase(dbName),
		postgres.WithUsername(dbName),
		postgres.WithPassword(dbName),
		postgres.BasicWaitStrategies(),
		network.WithNetworkName([]string{postgresDestName}, networkName),
	)
	testcontainers.CleanupContainer(t, postgresDestContainer)
	require.NoError(t, err)

	restore := testcontainers.GenericContainerRequest{
		Started: true,
		ContainerRequest: testcontainers.ContainerRequest{
			FromDockerfile: testcontainers.FromDockerfile{
				Context:   "../..",
				KeepImage: true,
				BuildOptionsModifier: func(ibo *build.ImageBuildOptions) {
					ibo.Version = build.BuilderBuildKit
				},
			},
			Env: map[string]string{
				"DB_HOST":              postgresDestName,
				"DB_PORT":              "5432",
				"DB_NAME":              dbName,
				"DB_USER":              dbName,
				"DB_PASSWORD":          dbName,
				"S3_ENDPOINT":          fmt.Sprintf("http://%s:8333", s3Name),
				"S3_ACCESS_KEY_ID":     "s3admin",
				"S3_SECRET_ACCESS_KEY": "s3secret",
				"S3_REGION":            "us-east-1",
				"S3_BUCKET":            "test-bucket",
				"S3_PATH_PREFIX":       "backups",
				"S3_SSL":               "false",
				"CRON_SCHEDULE":        "* * * * *",
				"DUMP_INFIX":           "_dev",
				"LOG_LEVEL":            "debug",
				"RESTORE_KEY":          key,
			},
			WaitingFor: &wait.LogStrategy{
				Occurrence:   1,
				Log:          "successfully restored database",
				PollInterval: 1 * time.Second,
			},
			Networks: []string{networkName},
		},
	}

	// Somebody is still connected, so the database cannot be replaced.
	disconnected := make(chan error, 1)

	go func() {
		_, _, execErr := postgresDestContainer.Exec(ctx, []string{"psql", "-U", "postgres", "-c", "select pg_sleep(600)"})
		disconnected <- execErr
	}()

	const connected = "select count(*) from pg_stat_activity where query = 'select pg_sleep(600)'"

	require.Eventually(t, func() bool {
		return runSQL(ctx, t, postgresDestContainer, connected) == "1"
	}, time.Minute, time.Second)

	failingRestore := restore
	failingRestore.WaitingFor = wait.ForExit().WithExitTimeout(time.Minute)

	failingRestoreContainer, err := testcontainers.GenericContainer(ctx, failingRestore)
	testcontainers.CleanupContainer(t, failingRestoreContainer)
	require.NoError(t, err)

	logs := readLogs(ctx, t, failingRestoreContainer)
	require.NotContains(t, logs, "successfully restored database")
	require.Contains(t, logs, "is being accessed by other users")

	state, err := failingRestoreContainer.State(ctx)
	require.NoError(t, err)
	require.NotZero(t, state.ExitCode)

	runSQL(ctx, t, postgresDestContainer,
		"select pg_terminate_backend(pid) from pg_stat_activity where query = 'select pg_sleep(600)'")
	require.NoError(t, <-disconnected)
	runSQL(ctx, t, postgresDestContainer, "create table not_in_the_dump ()")

	restoreContainer, err := testcontainers.GenericContainer(ctx, restore)

	testcontainers.CleanupContainer(t, restoreContainer)
	require.NoError(t, err)

	fmt.Println(readLogs(ctx, t, restoreContainer))
	require.Equal(t, "t", runSQL(ctx, t, postgresDestContainer, "select to_regclass('not_in_the_dump') is null"))
	require.Equal(t,
		runSQL(ctx, t, postgresSourceContainer, "select count(*) from pgbench_accounts"),
		runSQL(ctx, t, postgresDestContainer, "select count(*) from pgbench_accounts"),
	)
}

// runSQL returns what psql prints for one statement.
func runSQL(ctx context.Context, t *testing.T, container testcontainers.Container, statement string) string {
	t.Helper()

	code, output, err := container.Exec(ctx,
		[]string{"psql", "-U", "postgres", "-At", "-v", "ON_ERROR_STOP=1", "-c", statement},
		exec.Multiplexed(),
	)
	require.NoError(t, err)

	text, err := io.ReadAll(output)
	require.NoError(t, err)
	require.Zero(t, code, string(text))

	return strings.TrimSpace(string(text))
}

func readLogs(ctx context.Context, t *testing.T, container testcontainers.Container) string {
	t.Helper()

	reader, err := container.Logs(ctx)
	require.NoError(t, err)

	logs, err := io.ReadAll(reader)
	require.NoError(t, err)

	return string(logs)
}

func listObjects(ctx context.Context, t *testing.T, client *minio.Client, bucket string) []string {
	t.Helper()

	var keys []string

	for object := range client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Recursive: true}) {
		require.NoError(t, object.Err)

		keys = append(keys, object.Key)
	}

	return keys
}
