package sandbox

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/stacksandscripts/dressrehearsal/internal/copier"
	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// serving returns the running containers that see the data folder at the path
// its server says it is using. There is normally exactly one.
func serving(containers []Container, s Source, pg copier.Postgres) []Container {
	return slices.DeleteFunc(slices.Clone(containers), func(c Container) bool {
		return !c.Running || !slices.ContainsFunc(c.Mounts, func(m Mount) bool {
			rel, ok := pg.Folder, m.Source == s
			if !ok && s.Volume == "" {
				rel, ok = inside(filepath.Join(s.Path, pg.Folder), m.Source.Path)
			}
			return ok && path.Join(m.Destination, rel) == path.Clean(pg.ServerPath)
		})
	})
}

// copyPostgres makes a copy of a live server's files with Postgres's own backup
// tool, from the same image the server runs. The tool gets a container of its
// own that shares the server's network. Running it inside the live container
// instead could leave it there if this program is killed. It returns the ID of
// the live container it copied from.
func (r *Run) copyPostgres(ctx context.Context, servers []Container, pg copier.Postgres, volume string) (string, error) {
	err := errors.New("no server to copy it from")
	for _, c := range servers {
		if err = r.baseBackup(ctx, c, pg, volume); err == nil || ctx.Err() != nil {
			return c.ID, err
		}
	}
	return "", err
}

func (r *Run) baseBackup(ctx context.Context, c Container, pg copier.Postgres, volume string) error {
	user := c.PostgresUser
	if user == "" {
		user = "postgres"
	}
	if strings.ContainsAny(c.PostgresPassword, "\r\n") {
		return errors.New("the Postgres password has a line break, which can't be passed on")
	}
	flags := []string{
		"--rm", "--entrypoint", "pg_basebackup",
		"--user", fmt.Sprintf("%d:%d", pg.UID, pg.GID),
		"--mount", mountFlag([]string{"type=volume", "src=" + volume, "dst=" + copyDir, "volume-nocopy"}),
		"--memory", "512m", "--cpu-shares", "128",
		// The password goes through a pipe, so it never shows up in the list of
		// running commands.
		"--env-file", "/dev/stdin",
	}
	args := r.containerFrom(c.Image, "container:"+c.ID, flags,
		"--host", "127.0.0.1", "--port", strconv.Itoa(pg.Port), "--username", user, "--no-password",
		"--pgdata", path.Join(copyDir, pg.Folder),
		"--format", "plain", "--wal-method", "stream", "--checkpoint", "fast")
	_, stderr, err := r.d.RunInput(ctx, strings.NewReader("PGPASSWORD="+c.PostgresPassword+"\n"), args...)
	if err != nil {
		return docker.Error("Postgres couldn't make a copy", err, stderr)
	}
	return nil
}
