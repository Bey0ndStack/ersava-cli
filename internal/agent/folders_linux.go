package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// giveFolders hands a new folder to the user that a container runs as. Docker makes it for root when
// the image has no such folder, and a program that is not root then cannot write its first file. The
// authors often have a small container that does the same (Dify's init_permissions). Only a folder
// that is still empty is touched, and the containers that had it start again.
func (d *deployment) giveFolders(ctx context.Context, level []Service) error {
	given := map[string]bool{}
	var again []string
	for _, s := range level {
		if s.One.Role == "job" || len(s.One.Folders) == 0 {
			continue
		}
		mine := false
		for name := range s.One.Folders {
			if !given[name] {
				path, err := d.docker(ctx, "volume", "inspect", "--format", "{{.Mountpoint}}", folderVolume(d.plan.App, name))
				if err != nil {
					return err
				}
				path = d.hostPath(path)
				if !untouched(path) {
					continue
				}
				uid, gid, err := d.userOf(ctx, s.Name, s.Image)
				if err != nil {
					return err
				}
				if uid == 0 {
					continue
				}
				if err := os.Chown(path, uid, gid); err != nil {
					return err
				}
				given[name] = true
			}
			mine = true
		}
		if mine {
			ids, err := d.manyIDs(ctx, s.Name)
			if err != nil {
				return err
			}
			again = append(again, ids...)
		}
	}
	if len(again) == 0 {
		return nil
	}
	_, err := d.docker(ctx, append([]string{"restart", "--timeout", "10"}, again...)...)
	return err
}

// untouched: root has it, and nobody wrote into it.
func untouched(path string) bool {
	is, err := os.Lstat(path)
	if err != nil || !is.IsDir() {
		return false
	}
	owner, ok := is.Sys().(*syscall.Stat_t)
	inside, err := os.ReadDir(path)
	return ok && err == nil && owner.Uid == 0 && len(inside) == 0
}

// userOf is the number of the user that an image runs as. A name is looked up in the image's own
// list, which is read and not run.
func (d *deployment) userOf(ctx context.Context, service, image string) (uid, gid int, err error) {
	said, err := d.docker(ctx, "image", "inspect", "--format", "{{.Config.User}}", image)
	if err != nil || said == "" {
		return 0, 0, err
	}
	name, group, _ := strings.Cut(said, ":")
	if uid, err = strconv.Atoi(name); err == nil {
		if gid, err = strconv.Atoi(group); err != nil {
			gid = uid
		}
		return uid, gid, nil
	}
	ids, err := d.manyIDs(ctx, service)
	if err != nil || len(ids) == 0 {
		return 0, 0, err
	}
	var packed bytes.Buffer
	if err := d.run(ctx, nil, &packed, "docker", "cp", ids[0]+":/etc/passwd", "-"); err != nil {
		return 0, 0, nil // an image without a list: whoever it is cannot be known
	}
	uid, gid = numberOf(name, &packed)
	return uid, gid, nil
}

// numberOf finds a user in a list that Docker packed; 0 when it is not there.
func numberOf(name string, packed io.Reader) (uid, gid int) {
	files := tar.NewReader(packed)
	if _, err := files.Next(); err != nil {
		return 0, 0
	}
	list, _ := io.ReadAll(io.LimitReader(files, 1<<20))
	for _, line := range strings.Split(string(list), "\n") {
		if f := strings.Split(line, ":"); len(f) > 3 && f[0] == name {
			uid, _ = strconv.Atoi(f[2])
			gid, _ = strconv.Atoi(f[3])
		}
	}
	return uid, gid
}
