package pgtest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"

	// only register this in test. let the user bring its own pgx version
	_ "github.com/jackc/pgx/v5/stdlib"
)

func Test_WithDatabase(t *testing.T) {
	testCase := func(t *testing.T) {
		db := Connect(t)

		_, err := db.ExecContext(t.Context(), "CREATE TABLE myTable (id integer)")
		require.NoError(t, err, "Could not execute sql statement")
	}

	for idx := range 10 {
		t.Run(fmt.Sprintf("Iteration-%d", idx), testCase)
	}
}

func Test_SequentialTestsShareOneServer(t *testing.T) {
	var started []time.Time

	for idx := range 2 {
		t.Run(fmt.Sprintf("Test-%d", idx), func(t *testing.T) {
			var at time.Time
			err := Connect(t).QueryRowContext(t.Context(), "SELECT pg_postmaster_start_time()").Scan(&at)
			require.NoError(t, err)
			started = append(started, at)
		})
	}

	require.Len(t, started, 2)
	require.Equal(t, started[0], started[1], "the second test restarted postgres")
}

func Test_ServerStopsWhenTheTestBinaryExits(t *testing.T) {
	if os.Getenv("PGTEST_EXIT_HELPER") == "1" {
		fmt.Println(ConnectionString(t))
		return
	}

	helper := exec.Command(os.Args[0], "-test.run=^Test_ServerStopsWhenTheTestBinaryExits$")
	helper.Env = append(os.Environ(), "PGTEST_EXIT_HELPER=1")
	out, err := helper.Output()
	require.NoError(t, err)

	match := regexp.MustCompile(`host='([^']+)'`).FindSubmatch(out)
	require.NotNil(t, match, "no connection string in helper output: %s", out)
	data := string(match[1])

	require.Eventually(t, func() bool {
		_, err := os.Stat(data)
		return errors.Is(err, fs.ErrNotExist)
	}, 20*time.Second, 50*time.Millisecond, "postgres data %q survived the test binary", data)
}

func Test_CleanupSkipsADataDirectoryInUse(t *testing.T) {
	data := t.TempDir()
	lock := flock.New(filepath.Join(data, dataLockName))
	require.NoError(t, lock.Lock())

	require.True(t, inUse(data))

	require.NoError(t, lock.Close())
	require.False(t, inUse(data))
}

func TestSweepKeepsHeldSnapshots(t *testing.T) {
	workdir := t.TempDir()
	old := time.Now().Add(-time.Hour)

	for _, name := range []string{"pgtest-3", "pgtest-7"} {
		require.NoError(t, os.Mkdir(filepath.Join(workdir, name), 0o750))
		require.NoError(t, os.Chtimes(filepath.Join(workdir, name), old, old))
	}

	held := flock.New(filepath.Join(workdir, "pgtest-7", dataLockName))
	require.NoError(t, held.Lock())
	t.Cleanup(func() { _ = held.Close() })

	maxIndex, err := sweepSnapshots(nopLogger{}, workdir)
	require.NoError(t, err)

	require.Equal(t, 7, maxIndex)
	require.NoDirExists(t, filepath.Join(workdir, "pgtest-3"))
	require.DirExists(t, filepath.Join(workdir, "pgtest-7"))
}

func TestFailedStartFreesLocksAndData(t *testing.T) {
	data := filepath.Join(t.TempDir(), "pgtest-1")
	require.NoError(t, os.Mkdir(data, 0o750))

	dataLock := flock.New(filepath.Join(data, dataLockName))
	require.NoError(t, dataLock.Lock())

	port, lock, err := lockInstancePort(t.TempDir())
	require.NoError(t, err)

	proc := &pgProcess{log: nopLogger{}, port: port, data: data, lock: lock, dataLock: dataLock}
	require.NoError(t, proc.discardUnstarted())

	require.NoDirExists(t, data)
	free, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, free, "port lock still held")
	require.NoError(t, lock.Close())
}

func TestWrapperKillsAServerThatIgnoresSIGINT(t *testing.T) {
	data := t.TempDir()
	ready := filepath.Join(t.TempDir(), "ready")

	server := []string{"/bin/sh", "-c", `trap "" INT; : > "$1"; exec sleep 60`, "server", ready}
	cmd := exec.Command("/bin/sh", append([]string{"-c", stopOnEOF, "pgtest", data, "1"}, server...)...)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())

	require.Eventually(t, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "the server never started")
	require.NoError(t, stdin.Close())

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	select {
	case err := <-exited:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the wrapper still waits for a server that ignores SIGINT")
	}

	require.NoDirExists(t, data)
}

func Benchmark_PostgresStartup(b *testing.B) {
	Connect(b)

	b.ResetTimer()

	for b.Loop() {
		_ = Connect(b).Close()
	}
}
