package copier

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"modernc.org/sqlite"
)

const (
	sqliteHeader = "SQLite format 3\x00"

	// In the older journal mode, reading blocks the live app's writes, so read a
	// few megabytes at a time and leave gaps. SQLite starts again whenever the
	// app writes in a gap, so a busy database may never finish.
	pagesPerStep = 1000
	pause        = 20 * time.Millisecond
	maxRestarts  = 50
)

var errOpen = errors.New("couldn't open it")

var companionSuffixes = []string{"-wal", "-shm", "-journal"}

func isSQLite(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, len(sqliteHeader))
	_, err = io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, err
	}
	return string(head) == sqliteHeader, nil
}

// copySQLite copies a database that may be in use, through SQLite itself, and
// checks that the copy is sound.
func copySQLite(from, to string) error {
	err := backup(from, to, "mode=ro")
	if errors.Is(err, errOpen) {
		// A database in the newer "WAL" mode that nothing has open can't be opened
		// from a read-only mount. SQLite can read it if promised that nobody will
		// write to it, which has to be checked before and after.
		before, idle := idleState(from)
		if !idle {
			return err
		}
		if removeErr := removeDatabase(to); removeErr != nil {
			return removeErr
		}
		if immutableErr := backup(from, to, "mode=ro&immutable=1"); immutableErr != nil {
			return immutableErr
		}
		if after, idle := idleState(from); !idle || !sameFile(before, after) {
			return errors.New("the app started using it during the copy; try again")
		}
		err = nil
	}
	if err != nil {
		return err
	}
	return check(to)
}

// idleState describes the database file, and whether it looks unused.
func idleState(path string) (*syscall.Stat_t, bool) {
	for _, suffix := range companionSuffixes {
		if exists(path + suffix) {
			return nil, false
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, false
	}
	return info.Sys().(*syscall.Stat_t), true
}

func removeDatabase(path string) error {
	for _, suffix := range append([]string{""}, companionSuffixes...) {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func open(path, options string) (*sql.DB, error) {
	// There is nowhere to put temporary files in the helper container.
	name := url.URL{Scheme: "file", Path: path,
		RawQuery: options + "&_pragma=busy_timeout(10000)&_pragma=temp_store(memory)"}
	db, err := sql.Open("sqlite", name.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func backup(from, to, options string) error {
	db, err := open(from, options)
	if err != nil {
		return err
	}
	defer db.Close()

	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return fmt.Errorf("%w: %w", errOpen, err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(c any) error {
		source, ok := c.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("this build can't back up SQLite databases")
		}
		b, err := source.NewBackup((&url.URL{Scheme: "file", Path: to}).String())
		if err != nil {
			return fmt.Errorf("couldn't start copying it: %w", err)
		}
		// In WAL mode, reading never blocks the app, so take it in one go.
		if mode == "wal" {
			_, err = b.Step(-1)
		} else {
			err = inSteps(b)
		}
		return errors.Join(err, b.Finish())
	})
}

func inSteps(b *sqlite.Backup) error {
	restarts, copied := 0, 0
	for {
		more, err := b.Step(pagesPerStep)
		if err != nil || !more {
			return err
		}
		done := b.PageCount() - b.Remaining()
		if done <= copied {
			if restarts++; restarts > maxRestarts {
				return errors.New("the app writes to it too often to get a complete copy")
			}
		}
		copied = done
		time.Sleep(pause)
	}
}

// check asks SQLite whether the copy is sound.
func check(path string) error {
	db, err := open(path, "mode=rw")
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.Query("PRAGMA integrity_check(3)")
	if err != nil {
		return fmt.Errorf("couldn't check the copy: %w", err)
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("couldn't check the copy: %w", err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("it is damaged (%s)", strings.Join(problems, "; "))
	}
	return nil
}
