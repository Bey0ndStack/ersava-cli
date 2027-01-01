package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The same images are at two places. The digest is part of every name, so it does not matter who
// hands them out: Docker takes the approved bytes or nothing.
var mirrors = map[string]string{
	"public.ecr.aws/docker/library/":          "docker.io/library/",
	"public.ecr.aws/valkey/valkey":            "docker.io/valkey/valkey",
	"public.ecr.aws/nginx/nginx-unprivileged": "docker.io/nginxinc/nginx-unprivileged",
}

// mirrorOf is the other place of an image; empty when there is none, or when no digest would show
// that it is the same one.
func mirrorOf(image string) string {
	if !strings.Contains(image, "@sha256:") {
		return ""
	}
	for here, there := range mirrors {
		if rest, ok := strings.CutPrefix(image, here); ok {
			return there + rest
		}
	}
	return ""
}

// keepRoom gives back what builds keep for the next time, as soon as the disk gets narrow. That can
// be many gigabytes within a day, and a full disk stops every database on this server. All it
// costs is that the next build takes as long as the first.
func (h *Host) keepRoom(ctx context.Context) {
	if h.space == nil {
		return
	}
	if total, free := h.space(); total > 0 && free < max(leastFreeGB, total*leastFree) {
		_, _ = h.docker(ctx, "builder", "prune", "--force", "--all")
	}
}

const leastFreeGB, leastFree = 10.0, 0.25

// ensureImage brings an image here, from the one place or the other, and says under which name it
// is found. One that is here already is not asked for again.
func (h *Host) ensureImage(ctx context.Context, image string) (string, error) {
	names := []string{image}
	if mirror := mirrorOf(image); mirror != "" {
		names = append(names, mirror)
	}
	for _, name := range names {
		if _, err := h.docker(ctx, "image", "inspect", "--format", "{{.Id}}", name); err == nil {
			return name, nil
		}
	}
	var problems error
	for _, name := range names {
		_, err := h.docker(ctx, "pull", "--quiet", name)
		if err == nil {
			return name, nil
		}
		problems = errors.Join(problems, err)
	}
	return "", fmt.Errorf("an image could not be fetched: %w", problems)
}

// ensureShared fetches the images that are not built here: the proxy and the data stores.
func (d *deployment) ensureShared(ctx context.Context) error {
	wanted := []*string{&d.plan.ProxyImage}
	if d.plan.isMain(d.id.ServerID) {
		if d.plan.Database != nil {
			wanted = append(wanted, &d.plan.Database.Image)
		}
		if d.plan.Cache != nil {
			wanted = append(wanted, &d.plan.Cache.Image)
		}
	}
	if d.plan.Many != nil && d.plan.Many.FilesImage != "" {
		wanted = append(wanted, &d.plan.Many.FilesImage)
	}
	for _, image := range wanted {
		found, err := d.ensureImage(ctx, *image)
		if err != nil {
			return err
		}
		*image = found
	}
	return nil
}

var fromLine = regexp.MustCompile(`(?mi)^\s*FROM\s+(?:--\S+\s+)*(\S+)`)

// buildOne builds an image. If the place of a base image does not hand it out, the build runs once
// more with the other place in its stead.
func (d *deployment) buildOne(ctx context.Context, folder string, b Build, said *transcript) error {
	dockerfile := filepath.Join(folder, filepath.FromSlash(b.Dockerfile))
	args := []string{"build", "--file", dockerfile, "--tag", b.Image, "--label", labelApp + "=" + d.plan.App}
	for _, name := range slices.Sorted(maps.Keys(b.Args)) {
		args = append(args, "--build-arg", name+"="+b.Args[name])
	}
	if b.Target != "" {
		args = append(args, "--target", b.Target)
	}
	source := filepath.Join(folder, filepath.FromSlash(b.Context))
	var err error
	// a registry that is busy or away for a moment must not cost a build of half an hour
	for _, wait := range []time.Duration{0, 15 * time.Second, time.Minute} {
		if wait > 0 {
			if err := d.pause(ctx, wait); err != nil {
				return err
			}
			*said = transcript{}
		}
		if err = d.run(ctx, nil, said, "docker", append(slices.Clone(args), source)...); err == nil || !notHandedOut(logOf(err)) {
			return err
		}
		if wait == 0 {
			args = append(args, otherPlaces(dockerfile)...)
		}
	}
	return err
}

// otherPlaces leads the base images of a Dockerfile to where the same bytes are as well.
func otherPlaces(dockerfile string) []string {
	text, err := os.ReadFile(dockerfile)
	if err != nil {
		return nil
	}
	var args []string
	replaced := map[string]bool{}
	for _, from := range fromLine.FindAllStringSubmatch(string(text), -1) {
		if mirror := mirrorOf(from[1]); mirror != "" && !replaced[from[1]] {
			replaced[from[1]] = true
			args = append(args, "--build-context", from[1]+"=docker-image://"+mirror)
		}
	}
	return args
}

// notHandedOut: the build ended because an image could not be fetched, not because of the code.
func notHandedOut(log []string) bool {
	text := strings.Join(log, "\n")
	fetching := strings.Contains(text, "failed to resolve source metadata") || strings.Contains(text, "failed to copy") || strings.Contains(text, "toomanyrequests")
	// one that is not there, or not for us, is not there in a minute either
	final := strings.Contains(text, "not found") || strings.Contains(text, "insufficient_scope") || strings.Contains(text, "authorization failed")
	return fetching && !final
}
