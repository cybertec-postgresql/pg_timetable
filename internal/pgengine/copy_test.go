package pgengine_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/cybertec-postgresql/pg_timetable/internal/pgengine"
	"github.com/cybertec-postgresql/pg_timetable/internal/testutils"
	"github.com/stretchr/testify/assert"
)

func TestCopyFromFile(t *testing.T) {
	container, cleanup := testutils.SetupPostgresContainer(t)
	defer cleanup()
	ctx := context.Background()
	pge := container.Engine
	_, err := pge.CopyFromFile(ctx, "fake.csv", "COPY location FROM STDIN")
	assert.Error(t, err, "Should fail for missing file")
	_, err = pge.ConfigDb.Exec(ctx, "CREATE UNLOGGED TABLE csv_test(id integer, val text)")
	assert.NoError(t, err, "Should create temporary table")
	defer func() {
		_, err = pge.ConfigDb.Exec(ctx, "DROP TABLE csv_test")
		assert.NoError(t, err, "Should drop temporary table")
	}()
	assert.NoError(t, os.WriteFile("test.csv", []byte("1,foo\n2,bar"), 0666), "Should create source CSV file")
	cnt, err := pge.CopyFromFile(ctx, "test.csv", "COPY csv_test FROM STDIN (FORMAT csv)")
	assert.NoError(t, err, "Should copy from file")
	assert.True(t, cnt == 2, "Should copy exactly 2 rows")
	assert.NoError(t, os.RemoveAll("test.csv"), "Test output should be removed")
}

func TestCopyToFile(t *testing.T) {
	container, cleanup := testutils.SetupPostgresContainer(t)
	defer cleanup()
	ctx := context.Background()
	pge := container.Engine
	_, err := pge.CopyToFile(ctx, "", "COPY location TO STDOUT")
	assert.Error(t, err, "Should fail for empty file name")
	cnt, err := pge.CopyToFile(ctx, "test.csv", "COPY (SELECT generate_series(1,5)) TO STDOUT (FORMAT csv)")
	assert.NoError(t, err, "Should copy to file")
	assert.True(t, cnt == 5, "Should copy exactly 5 rows")
	assert.NoError(t, os.RemoveAll("test.csv"), "Test output should be removed")
}

func TestCopyFromProgram(t *testing.T) {
	container, cleanup := testutils.SetupPostgresContainer(t)
	defer cleanup()
	pge := container.Engine
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := pge.ConfigDb.Exec(ctx, "CREATE UNLOGGED TABLE program_test(id integer)")
	assert.NoError(t, err, "Should create table")

	cnt, err := pge.CopyFromProgram(ctx, "COPY program_test FROM STDIN", "printf", "1\\n2\\n")
	assert.NoError(t, err, "Should copy from program")
	assert.EqualValues(t, 2, cnt, "Should copy exactly 2 rows")

	// the program still writes after the server has refused the first row
	_, err = pge.CopyFromProgram(ctx, "COPY program_test FROM STDIN", "yes", "not a number")
	assert.ErrorContains(t, err, "invalid input syntax for type integer")
	assert.NoError(t, ctx.Err(), "Should return without waiting for the timeout")
}

func TestCopyErrors(t *testing.T) {
	initmockdb(t)
	pge := pgengine.NewDB(mockPool, "pgengine_unit_test")
	defer mockPool.Close()
	_, err := pge.CopyFromFile(context.Background(), "foo", "boo")
	assert.Error(t, err, "Should fail in pgxmock Acquire()")
	_, err = pge.CopyToFile(context.Background(), "foo", "boo")
	assert.Error(t, err, "Should fail in pgxmock Acquire()")
}
