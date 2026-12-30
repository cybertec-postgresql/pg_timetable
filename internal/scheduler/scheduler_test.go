package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cybertec-postgresql/pg_timetable/internal/config"
	"github.com/cybertec-postgresql/pg_timetable/internal/log"
	"github.com/cybertec-postgresql/pg_timetable/internal/otel"
	"github.com/cybertec-postgresql/pg_timetable/internal/testutils"
)

func TestExecuteChainCancelledContextCleansUp(t *testing.T) {
	container, cleanup := testutils.SetupPostgresContainer(t)
	defer cleanup()

	pge := container.Engine
	ctx := context.Background()
	sch := New(pge, log.Init(config.LoggingOpts{LogLevel: "panic", LogDBLevel: "none"}), otel.NewNoop())

	var chainID int
	err := pge.ConfigDb.QueryRow(ctx, `
		INSERT INTO timetable.chain(chain_name, max_instances)
		VALUES ('cancel_cleanup_test', 16) RETURNING chain_id`).Scan(&chainID)
	require.NoError(t, err)

	_, err = pge.ConfigDb.Exec(ctx, `
		INSERT INTO timetable.task(chain_id, task_order, kind, command)
		VALUES ($1, 1, 'SQL', 'SELECT pg_sleep(0.5)')`, chainID)
	require.NoError(t, err)

	// Cancel the worker context while the task is sleeping, mimicking notify_chain_stop().
	execCtx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	chains := make(chan Chain, 1)
	chains <- Chain{ChainID: chainID, MaxInstances: 16}
	sch.chainWorker(execCtx, chains)

	// The stale active_chain row must be gone: cleanup must succeed despite the
	// cancelled context.
	var count int
	err = pge.ConfigDb.QueryRow(ctx,
		"SELECT count(*) FROM timetable.active_chain WHERE chain_id = $1", chainID).Scan(&count)
	require.NoError(t, err)
	assert.Zero(t, count, "active_chain entry must be removed even when the execution context was cancelled")
}

func TestExecuteChainCommitsAfterDetachedTimeout(t *testing.T) {
	container, cleanup := testutils.SetupPostgresContainer(t)
	defer cleanup()

	// A chain that runs longer than DetachedTimeout must still commit:
	// the timeout bounds cleanup, not the chain.
	defer func(d time.Duration) { log.DetachedTimeout = d }(log.DetachedTimeout)
	log.DetachedTimeout = 200 * time.Millisecond

	pge := container.Engine
	ctx := context.Background()
	sch := New(pge, log.Init(config.LoggingOpts{LogLevel: "panic", LogDBLevel: "none"}), otel.NewNoop())

	_, err := pge.ConfigDb.Exec(ctx, "CREATE TABLE detached_timeout_test (id int)")
	require.NoError(t, err)

	var chainID int
	err = pge.ConfigDb.QueryRow(ctx, `
		INSERT INTO timetable.chain(chain_name, max_instances)
		VALUES ('detached_timeout_test', 16) RETURNING chain_id`).Scan(&chainID)
	require.NoError(t, err)

	_, err = pge.ConfigDb.Exec(ctx, `
		INSERT INTO timetable.task(chain_id, task_order, kind, command, autonomous)
		VALUES ($1, 1, 'SQL', 'INSERT INTO detached_timeout_test SELECT 1 FROM pg_sleep(0.5)', false)`, chainID)
	require.NoError(t, err)

	sch.executeChain(ctx, Chain{ChainID: chainID, MaxInstances: 16})

	var count int
	err = pge.ConfigDb.QueryRow(ctx, "SELECT count(*) FROM detached_timeout_test").Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 1, count, "chain transaction must be committed")
}

func TestRun(t *testing.T) {
	container, cleanup := testutils.SetupPostgresContainer(t)
	defer cleanup()

	pge := container.Engine
	require.NotNil(t, pge.ConfigDb, "ConfigDB should be initialized")

	err := pge.ExecuteCustomScripts(context.Background(), "../../samples/Exclusive.sql")
	assert.NoError(t, err, "Creating interval tasks failed")
	err = pge.ExecuteCustomScripts(context.Background(), "../../samples/Autonomous.sql")
	assert.NoError(t, err, "Creating autonomous tasks failed")
	err = pge.ExecuteCustomScripts(context.Background(), "../../samples/RemoteDB.sql")
	assert.NoError(t, err, "Creating remote tasks failed")
	err = pge.ExecuteCustomScripts(context.Background(), "../../samples/Basic.sql")
	assert.NoError(t, err, "Creating sql tasks failed")
	err = pge.ExecuteCustomScripts(context.Background(), "../../samples/NoOp.sql")
	assert.NoError(t, err, "Creating built-in tasks failed")
	err = pge.ExecuteCustomScripts(context.Background(), "../../samples/Shell.sql")
	assert.NoError(t, err, "Creating program tasks failed")
	err = pge.ExecuteCustomScripts(context.Background(), "../../samples/ManyTasks.sql")
	assert.NoError(t, err, "Creating many tasks failed")
	sch := New(pge, log.Init(config.LoggingOpts{LogLevel: "panic", LogDBLevel: "none"}), otel.NewNoop())
	assert.NoError(t, sch.StartChain(context.Background(), 1))
	assert.ErrorContains(t, sch.StopChain(context.Background(), -1), "No running chain found")
	go func() {
		time.Sleep(10 * time.Second)
		sch.Shutdown()
	}()
	assert.Equal(t, 1, max(0, 1))
	assert.Equal(t, 1, max(1, 0))
	assert.True(t, sch.IsReady())
	assert.Equal(t, ShutdownStatus, sch.Run(context.Background()))
}

func TestRunTermination(t *testing.T) {
	container, cleanup := testutils.SetupPostgresContainer(t)
	defer cleanup()
	pge := container.Engine

	tests := []struct {
		name            string
		shutdownTimeout int
		finished        bool
	}{
		{"running chain finishes within shutdown timeout", 30, true},
		{"running chain is aborted and logged without shutdown timeout", 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var chainID int
			require.NoError(t, pge.ConfigDb.QueryRow(ctx, `
				INSERT INTO timetable.chain(chain_name) VALUES ($1) RETURNING chain_id`, tc.name).Scan(&chainID))
			_, err := pge.ConfigDb.Exec(ctx, `
				INSERT INTO timetable.task(chain_id, task_order, kind, command)
				VALUES ($1, 1, 'SQL', 'SELECT pg_sleep(2)')`, chainID)
			require.NoError(t, err)

			pge.Resource.ShutdownTimeout = tc.shutdownTimeout
			sch := New(pge, log.Init(config.LoggingOpts{LogLevel: "panic", LogDBLevel: "none"}), otel.NewNoop())
			require.NoError(t, sch.StartChain(ctx, chainID))
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			status := make(chan RunStatus)
			go func() { status <- sch.Run(runCtx) }()

			count := func(sql string, args ...any) (n int) {
				assert.NoError(t, pge.ConfigDb.QueryRow(ctx, sql, args...).Scan(&n))
				return
			}
			require.Eventually(t, func() bool {
				return count("SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND query = 'SELECT pg_sleep(2)'") == 1
			}, 10*time.Second, 50*time.Millisecond)
			cancel()
			select {
			case st := <-status:
				assert.Equal(t, ContextCancelledStatus, st)
			case <-time.After(20 * time.Second):
				t.Fatal("scheduler did not terminate")
			}
			assert.False(t, sch.IsReady())
			assert.Zero(t, count("SELECT count(*) FROM timetable.active_chain WHERE chain_id = $1", chainID))

			var returnCode int
			require.NoError(t, pge.ConfigDb.QueryRow(ctx,
				"SELECT returncode FROM timetable.execution_log WHERE chain_id = $1", chainID).Scan(&returnCode))
			assert.Equal(t, tc.finished, returnCode == 0)
		})
	}
}
