package pgtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gofrs/flock"
)

// SIGINT is postgres's fast shutdown, which releases its shared memory and semaphores. A server
// that missed it, as one that got it before it installed its handlers, is killed after a grace period.
const stopOnEOF = `data=$1; grace=$2; shift 2; "$@" & pg=$!; read -r line; kill -INT "$pg"; (sleep "$grace"; kill -KILL "$pg") 2>/dev/null & timer=$!; wait "$pg"; kill "$timer" 2>/dev/null; rm -rf "$data"`

const stopGraceSeconds = "10"

const dataLockName = "pgtest.lock"

func isVerbose() bool {
	v := os.Getenv("PGTEST_VERBOSE")
	return v == "1" || v == "true"
}

type pgProcess struct {
	log        logger
	port       int
	data       string
	lock       *flock.Flock
	dataLock   *flock.Flock
	cmd        *exec.Cmd
	stopOnExit io.WriteCloser
}

func pgStart(log logger, config Config) (*pgProcess, error) {
	tempdir := os.TempDir()

	data, dataLock, err := prepareSnapshot(log, config)
	if err != nil {
		return nil, fmt.Errorf("prepare snapshot: %w", err)
	}

	port, lock, err := lockInstancePort(tempdir)
	if err != nil {
		_ = dataLock.Close()
		_ = os.RemoveAll(data)
		return nil, fmt.Errorf("get instance port: %w", err)
	}

	args := []string{
		"-c", stopOnEOF, "pgtest", data, stopGraceSeconds, config.Binary,
		"-F",
		"-D", data + "/pgdata",
		"-p", strconv.Itoa(port),
		"-c", "listen_addresses=",
		"-c", "autovacuum=off",
		"-c", "unix_socket_directories=" + data,
	}

	if !isVerbose() {
		args = append(args, "-c", "log_min_messages=warning")
	}

	instance := &pgProcess{
		log:      log,
		data:     data,
		port:     port,
		lock:     lock,
		dataLock: dataLock,
		cmd:      exec.Command("/bin/sh", args...),
	}

	if isVerbose() {
		instance.cmd.Stderr = logWriter(log, "postgres")
	}

	// Own process group: a Ctrl-C in the terminal must not kill the shell before it cleans up.
	instance.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	instance.stopOnExit, err = instance.cmd.StdinPipe()
	if err != nil {
		_ = instance.discardUnstarted()
		return nil, fmt.Errorf("open postgres stdin: %w", err)
	}

	log.Logf("Starting new postgres instance on port %d", port)
	if err := instance.cmd.Start(); err != nil {
		_ = instance.discardUnstarted()
		return nil, fmt.Errorf("starting postgres process: %w", err)
	}

	return instance, nil
}

func (proc *pgProcess) discardUnstarted() error {
	if err := proc.lock.Close(); err != nil {
		proc.log.Logf("could not close postgres instance lock: %s", err)
	}

	if err := proc.dataLock.Close(); err != nil {
		proc.log.Logf("could not close postgres data lock: %s", err)
	}

	if err := os.RemoveAll(proc.data); err != nil {
		return fmt.Errorf("cleanup pgdata: %w", err)
	}

	return nil
}

func (proc *pgProcess) dns(dbname string) string {
	return fmt.Sprintf(
		"user=postgres host='%s' port=%d dbname='%s' sslmode=disable",
		proc.data, proc.port, dbname,
	)
}

func prepareSnapshot(log logger, config Config) (string, *flock.Flock, error) {
	lockfile := filepath.Join(config.Workdir, "snapshots.lock")

	lock := flock.New(lockfile)
	defer func() { _ = lock.Close() }()

	if err := lock.Lock(); err != nil {
		return "", nil, fmt.Errorf("getting lockfile")
	}

	defer func() { _ = lock.Unlock() }()

	maxIndex, err := sweepSnapshots(log, config.Workdir)
	if err != nil {
		return "", nil, err
	}

	data := filepath.Join(config.Workdir, fmt.Sprintf("pgtest-%d", maxIndex+1))

	log.Logf("Setup pgdata at %q", data)
	if err := exec.Command("cp", "-r", config.Snapshot, data).Run(); err != nil {
		return "", nil, fmt.Errorf("copy snapshot to %q: %w", data, err)
	}

	dataLock := flock.New(filepath.Join(data, dataLockName))
	if err := dataLock.Lock(); err != nil {
		_ = os.RemoveAll(data)
		return "", nil, fmt.Errorf("lock pgdata %q: %w", data, err)
	}

	return data, dataLock, nil
}

func sweepSnapshots(log logger, workdir string) (maxIndex int, err error) {
	entries, err := fs.ReadDir(os.DirFS(workdir), ".")
	if err != nil {
		return 0, fmt.Errorf("read directory")
	}

	pName := regexp.MustCompile("pgtest-([0-9]+)")

	for _, entry := range entries {
		match := pName.FindStringSubmatch(entry.Name())
		if !entry.IsDir() || match == nil {
			continue
		}

		idx, _ := strconv.Atoi(match[1])
		maxIndex = max(maxIndex, idx)

		info, err := entry.Info()
		if err != nil {
			continue
		}

		snapshot := filepath.Join(workdir, entry.Name())
		if time.Since(info.ModTime()) > 10*time.Minute && !inUse(snapshot) {
			log.Logf("Removing old snapshot at %q", snapshot)
			_ = os.RemoveAll(snapshot)
		}
	}

	return maxIndex, nil
}

func inUse(data string) bool {
	lock := flock.New(filepath.Join(data, dataLockName))
	defer func() { _ = lock.Close() }()

	locked, err := lock.TryLock()
	return err == nil && !locked
}

func lockInstancePort(tempdir string) (int, *flock.Flock, error) {
	for port := 20000; port < 21000; port++ {
		//goland:noinspection GoResourceLeak
		lock := flock.New(filepath.Join(tempdir, fmt.Sprintf("pgtest-%d.lock", port)))

		locked, err := lock.TryLock()
		if err != nil {
			return 0, nil, fmt.Errorf("getting postgres lock")
		}

		if locked {
			return port, lock, nil
		}

		// close lock file if we did not use it
		_ = lock.Close()
	}

	return 0, nil, errors.New("no free port found for postgres")
}

var instance atomic.Int32

type pgInstance struct {
	URL    string
	dbname string
	proc   *pgProcess
}

func (proc *pgProcess) Instance(ctx context.Context) (*pgInstance, error) {
	db, err := connect(ctx, proc.log, proc.dns("postgres"))
	if err != nil {
		return nil, fmt.Errorf("connect to master instance: %w", err)
	}

	defer func() { _ = db.Close() }()

	dbname := fmt.Sprintf("db%d", instance.Add(1))
	if _, err := db.ExecContext(ctx, "CREATE DATABASE "+dbname); err != nil {
		return nil, fmt.Errorf("create child database: %w", err)
	}

	return &pgInstance{URL: proc.dns(dbname), proc: proc, dbname: dbname}, nil
}

func (inst *pgInstance) Close() error {
	parentUrl := inst.proc.dns("postgres")
	log := inst.proc.log
	dbname := inst.dbname
	go func() {
		db, err := connect(context.Background(), log, parentUrl)
		if err != nil {
			return
		}

		defer func() { _ = db.Close() }()

		_, _ = db.Exec("DROP DATABASE " + dbname)
	}()

	return nil
}
