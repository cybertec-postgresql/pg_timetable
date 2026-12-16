package pgengine_test

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cybertec-postgresql/pg_timetable/internal/config"
	"github.com/cybertec-postgresql/pg_timetable/internal/log"
	"github.com/cybertec-postgresql/pg_timetable/internal/otel"
	"github.com/cybertec-postgresql/pg_timetable/internal/pgengine"
	"github.com/cybertec-postgresql/pg_timetable/internal/scheduler"
	"github.com/cybertec-postgresql/pg_timetable/internal/testutils"
)

func TestInitAndTestConfigDBConnection(t *testing.T) {
	container, cleanup := testutils.SetupPostgresContainer(t)
	defer cleanup()

	ctx := context.Background()
	pge := container.Engine

	require.NotNil(t, pge.ConfigDb, "ConfigDB should be initialized")

	t.Run("Check timetable tables", func(t *testing.T) {
		var oid int
		tableNames := []string{"task", "chain", "parameter", "log", "execution_log", "active_session", "active_chain"}
		for _, tableName := range tableNames {
			err := pge.ConfigDb.QueryRow(ctx, fmt.Sprintf("SELECT COALESCE(to_regclass('timetable.%s'), 0) :: int", tableName)).Scan(&oid)
			assert.NoError(t, err, fmt.Sprintf("Query for %s existence failed", tableName))
			assert.NotEqual(t, pgengine.InvalidOid, oid, fmt.Sprintf("timetable.%s table doesn't exist", tableName))
		}
	})

	t.Run("Check timetable functions", func(t *testing.T) {
		var oid int
		funcNames := []string{"add_task(timetable.command_kind, TEXT, BIGINT, DOUBLE PRECISION)",
			"add_job(TEXT, timetable.cron, TEXT, JSONB, timetable.command_kind, TEXT, INTEGER, BOOLEAN, BOOLEAN, BOOLEAN, BOOLEAN, TEXT)",
			"is_cron_in_time(timetable.cron, timestamptz)"}
		for _, funcName := range funcNames {
			err := pge.ConfigDb.QueryRow(ctx, fmt.Sprintf("SELECT COALESCE(to_regprocedure('timetable.%s'), 0) :: int", funcName)).Scan(&oid)
			assert.NoError(t, err, fmt.Sprintf("Query for %s existence failed", funcName))
			assert.NotEqual(t, pgengine.InvalidOid, oid, fmt.Sprintf("timetable.%s function doesn't exist", funcName))
		}
	})

	t.Run("Check JSON Schema validator is not installed", func(t *testing.T) {
		assertJSONSchemaFunctionsDropped(t, pge)
	})

	t.Run("Check timetable.cron type input", func(t *testing.T) {
		stmts := []string{
			//cron
			"SELECT '0 1 1 * 1' :: timetable.cron",
			"SELECT '0 1 1 * 1,2' :: timetable.cron",
			"SELECT '0 1 1 * 1,2,3' :: timetable.cron",
			"SELECT '0 1 * * 1/4' :: timetable.cron",
			"SELECT '0 * * 7 1-4' :: timetable.cron",
			"SELECT '0 * * * 2/4' :: timetable.cron",
			"SELECT '* * * * *' :: timetable.cron",
			"SELECT '*/2 */2 * * *' :: timetable.cron",
			// predefined
			"SELECT '@reboot' :: timetable.cron",
			"SELECT '@every 1 sec' ::  timetable.cron",
			"SELECT '@after 1 sec' ::  timetable.cron"}
		for _, stmt := range stmts {
			_, err := pge.ConfigDb.Exec(ctx, stmt)
			assert.NoError(t, err, fmt.Sprintf("Wrong input cron format: %s", stmt))
		}
	})

	t.Run("Check connection closing", func(t *testing.T) {
		pge.Finalize()
		assert.Nil(t, pge.ConfigDb, "Connection isn't closed properly")
		// reinit connection to execute teardown actions - create new container
		newContainer, newCleanup := testutils.SetupPostgresContainer(t)
		defer newCleanup()
		pge = newContainer.Engine
	})

}

func TestFailedConnect(t *testing.T) {
	c := config.NewCmdOptions("--connstr='host=fake'", "-c", "pgengine_test")
	ctx, cancel := context.WithTimeout(context.Background(), pgengine.WaitTime*2)
	defer cancel()
	pools := func() int { // running pgxpool background goroutines
		buf := make([]byte, 1<<20)
		return strings.Count(string(buf[:runtime.Stack(buf, true)]), "created by github.com/jackc/pgx/v5/pgxpool.NewWithConfig")
	}
	before := pools()
	_, err := pgengine.New(ctx, *c, log.Init(config.LoggingOpts{LogLevel: "panic", LogDBLevel: "none"}))
	assert.ErrorIs(t, err, ctx.Err())
	assert.Eventually(t, func() bool { return pools() <= before }, time.Second, 10*time.Millisecond, "connection pool leaked")
}

func TestInvalidConnString(t *testing.T) {
	c := config.NewCmdOptions("--connstr=foo", "-c", "pgengine_test")
	_, err := pgengine.New(context.Background(), *c, log.Init(config.LoggingOpts{LogLevel: "panic", LogDBLevel: "none"}))
	assert.Error(t, err)
}

func TestSchedulerFunctions(t *testing.T) {
	container, cleanup := testutils.SetupPostgresContainer(t)
	defer cleanup()

	ctx := context.Background()
	pge := container.Engine

	t.Run("Check DeleteChainConfig function", func(t *testing.T) {
		assert.Equal(t, false, pge.DeleteChain(ctx, 0), "Should not delete in clean database")
	})

	t.Run("Check GetChainElements function", func(t *testing.T) {
		var chains []pgengine.ChainTask
		tx, txid, err := pge.StartTransaction(ctx)
		assert.NoError(t, err, "Should start transaction")
		assert.Greater(t, txid, int64(0), "Should return transaction id")
		assert.NoError(t, pge.GetChainElements(ctx, &chains, 0), "Should no error in clean database")
		assert.Empty(t, chains, "Should be empty in clean database")
		assert.NoError(t, tx.Commit(ctx))
	})

	t.Run("Check GetChainElements returns only live tasks", func(t *testing.T) {
		var chainID int
		err := pge.ConfigDb.QueryRow(ctx,
			`INSERT INTO timetable.chain (chain_name, run_at) VALUES ('live_flag_chain', '@reboot') RETURNING chain_id`).Scan(&chainID)
		assert.NoError(t, err, "Should insert chain")
		_, err = pge.ConfigDb.Exec(ctx,
			`INSERT INTO timetable.task (chain_id, task_order, command, live) VALUES ($1, 10, 'SELECT 1', TRUE), ($1, 20, 'SELECT 2', FALSE)`, chainID)
		assert.NoError(t, err, "Should insert tasks")
		var tasks []pgengine.ChainTask
		assert.NoError(t, pge.GetChainElements(ctx, &tasks, chainID), "Should return tasks")
		assert.Len(t, tasks, 1, "Disabled task should be filtered out")
		assert.Equal(t, "SELECT 1", tasks[0].Command, "Only the live task should be returned")
		_, err = pge.ConfigDb.Exec(ctx, `DELETE FROM timetable.chain WHERE chain_id = $1`, chainID)
		assert.NoError(t, err)
	})

	t.Run("Check GetChainParamValues function", func(t *testing.T) {
		var paramVals []string
		tx, txid, err := pge.StartTransaction(ctx)
		assert.NoError(t, err, "Should start transaction")
		assert.Greater(t, txid, int64(0), "Should return transaction id")
		assert.NoError(t, pge.GetChainParamValues(ctx, &paramVals, &pgengine.ChainTask{
			TaskID:  0,
			ChainID: 0}), "Should no error in clean database")
		assert.Empty(t, paramVals, "Should be empty in clean database")
		assert.NoError(t, tx.Commit(ctx))
	})

	t.Run("Check InsertChainRunStatus function", func(t *testing.T) {
		var res bool
		assert.NotPanics(t, func() { res = pge.InsertChainRunStatus(ctx, 0, 1) },
			"Should no error in clean database")
		assert.True(t, res, "Active chain should be inserted")
	})

	t.Run("Check RemoveChainRunStatus removes one instance only", func(t *testing.T) {
		const chainID = 4242
		require.True(t, pge.InsertChainRunStatus(ctx, chainID, 16))
		require.True(t, pge.InsertChainRunStatus(ctx, chainID, 16))
		pge.RemoveChainRunStatus(ctx, chainID)
		var count int
		require.NoError(t, pge.ConfigDb.QueryRow(ctx,
			"SELECT count(*) FROM timetable.active_chain WHERE chain_id = $1", chainID).Scan(&count))
		assert.Equal(t, 1, count, "Other running instance must keep its slot")
		pge.RemoveChainRunStatus(ctx, chainID)
	})

	t.Run("Check ExecuteSQLCommand function", func(t *testing.T) {
		tx, txid, err := pge.StartTransaction(ctx)
		assert.NoError(t, err, "Should start transaction")
		assert.Greater(t, txid, int64(0), "Should return transaction id")
		f := func(sql string, params []string) error {
			err := pge.ExecuteSQLCommand(ctx, tx, &pgengine.ChainTask{Command: sql}, params)
			return err
		}
		assert.Error(t, f("", nil), "Should error for empty script")
		assert.Error(t, f(" 	", nil), "Should error for whitespace only script")
		assert.NoError(t, f(";", nil), "Simple query with nil as parameters argument")
		assert.NoError(t, f(";", []string{}), "Simple query with empty slice as parameters argument")
		assert.NoError(t, f("SELECT $1::int4", []string{"[42]"}), "Simple query with non empty parameters")
		assert.NoError(t, f("SELECT $1::int4", []string{"[42]", `[14]`}), "Simple query with doubled parameters")
		assert.NoError(t, f("SELECT $1::int4, $2::text", []string{`[42, "hey"]`}), "Simple query with two parameters")

		assert.NoError(t, tx.Commit(ctx))
	})

}

func TestGetRemoteDBTransaction(t *testing.T) {
	container, cleanup := testutils.SetupPostgresContainer(t)
	defer cleanup()
	ctx := context.Background()
	pge := container.Engine
	remoteDb, err := pge.GetRemoteDBConnection(context.Background(), container.ConnStr)
	defer pge.FinalizeDBConnection(ctx, remoteDb)
	require.NoError(t, err, "remoteDB should be initialized")
	require.NotNil(t, remoteDb, "remoteDB should be initialized")

	assert.NoError(t, pge.SetRole(ctx, remoteDb, "scheduler"),
		"Set Role failed")
	assert.NotPanics(t, func() { pge.ResetRole(ctx, remoteDb) }, "Reset Role failed")
	pge.FinalizeDBConnection(ctx, remoteDb)
	assert.NotNil(t, remoteDb, "Connection isn't closed properly")
}

func TestSamplesScripts(t *testing.T) {
	container, cleanup := testutils.SetupPostgresContainer(t)
	defer cleanup()

	files, err := os.ReadDir("../../samples")
	assert.NoError(t, err, "Cannot read samples directory")
	l := log.Init(config.LoggingOpts{LogLevel: "panic", LogDBLevel: "none"})
	pge := container.Engine
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, pge.ExecuteCustomScripts(ctx, "../../samples/"+f.Name()),
			"Sample query failed: ", f.Name())
		// either context should be cancelled or 'shutdown.sql' will terminate the session
		assert.True(t, scheduler.New(pge, l, otel.NewNoop()).Run(ctx) > scheduler.RunningStatus)
		_, err = pge.ConfigDb.Exec(context.Background(),
			"TRUNCATE timetable.task, timetable.chain CASCADE")
		assert.NoError(t, err)
	}
}
