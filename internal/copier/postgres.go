package copier

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Postgres is a data folder that a running Postgres server is using.
type Postgres struct {
	Folder     string // relative to the mount
	ServerPath string // what the server calls that folder, inside its container
	Port       int
	UID, GID   uint32 // owner of the folder
}

// readPostgres reads the note a running server leaves in its data folder.
// inUse is false if there is none, which means no server has the folder open.
func readPostgres(root, folder string) (pg Postgres, inUse bool, err error) {
	dir := filepath.Join(root, folder)
	note, err := os.ReadFile(filepath.Join(dir, "postmaster.pid"))
	if errors.Is(err, fs.ErrNotExist) {
		return pg, false, nil
	}
	if err != nil {
		return pg, false, readError(filepath.Join(folder, "postmaster.pid"), err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return pg, false, readError(folder, err)
	}
	stat := info.Sys().(*syscall.Stat_t)

	// The lines are: process ID, data folder, start time, port, and more.
	lines := strings.Split(string(note), "\n")
	if len(lines) < 4 {
		return pg, false, fmt.Errorf("couldn't read the Postgres server's details in %s", folder)
	}
	port, err := strconv.Atoi(strings.TrimSpace(lines[3]))
	if err != nil {
		return pg, false, fmt.Errorf("couldn't read the Postgres server's details in %s", folder)
	}
	return Postgres{folder, strings.TrimSpace(lines[1]), port, stat.Uid, stat.Gid}, true, nil
}

// SamePostgres checks that the copy of a data folder came from the live one, and
// not from some other server that happened to answer. Every database cluster has
// a random number at the start of its control file.
func SamePostgres(src, dst, folder string) error {
	var ids [2][]byte
	for i, root := range []string{src, dst} {
		data, err := os.ReadFile(filepath.Join(root, folder, "global", "pg_control"))
		if err != nil || len(data) < 8 {
			return errors.New("couldn't confirm that the copy is of the right Postgres database")
		}
		ids[i] = data[:8]
	}
	if !bytes.Equal(ids[0], ids[1]) {
		return errors.New("the Postgres server that answered belongs to a different database")
	}
	return nil
}
