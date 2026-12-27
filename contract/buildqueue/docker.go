package buildqueue

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"github.com/lengzhao/GoChainKit/contract/artifact"
	cc "github.com/lengzhao/vm/cap/compiler"
	"os/exec"
	"strings"
	"time"
)

// Docker maps trusted protocol profiles to immutable local image IDs.
type Docker map[Profile]string

// ValidWorker checks the protocol profile and immutable worker reference.
func ValidWorker(p Profile, image string) bool {
	return strings.HasPrefix(image, "sha256:") && artifact.ValidDigest(image[7:]) && artifact.ValidDigest(p.Compiler) && artifact.ValidDigest(p.Runtime)
}

type limited struct {
	buf   bytes.Buffer
	limit int
}

func (w *limited) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.buf.Len() {
		return 0, fmt.Errorf("worker output exceeded %d bytes", w.limit)
	}
	return w.buf.Write(p)
}
func (d Docker) Build(ctx context.Context, p Profile, source string) ([]byte, error) {
	image := d[p]
	if !strings.HasPrefix(image, "sha256:") || !artifact.ValidDigest(strings.TrimPrefix(image, "sha256:")) {
		return nil, fmt.Errorf("missing pinned toolchain")
	}
	name := "gck-" + strings.ToLower(rand.Text())
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--name", name, "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user=65534:65534", "--pids-limit=96", "--cpus=1", "--memory=2g", "--memory-swap=2g", "--tmpfs=/tmp:rw,nosuid,nodev,size=1g,mode=1777", "--workdir=/tmp", "--env=HOME=/tmp", "--env=GOMAXPROCS=1", "--env=GOTOOLCHAIN=local", "--env=GOPROXY=off", "--log-driver=none", "-i", image)
	out, diag := &limited{limit: artifact.MaxPackage}, &limited{limit: 8192}
	cmd.Stdin = strings.NewReader(source)
	cmd.Stdout = out
	cmd.Stderr = diag
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		remove := exec.CommandContext(cleanup, "docker", "rm", "-f", name)
		remove.WaitDelay = time.Second
		if e := remove.Run(); e != nil {
			return nil, fmt.Errorf("worker %s: %w (%s), check cleanup: %v", name, err, diag.buf.String(), e)
		}
		return nil, fmt.Errorf("worker: %w (%s)", err, diag.buf.String())
	}
	if out.buf.Len() <= 16 {
		switch code := cc.Code(out.buf.String()); code {
		case cc.SourceSyntax, cc.SourceType, cc.SourcePolicy:
			return nil, &cc.SourceError{Code: code, Cause: fmt.Errorf("worker: %s", code)}
		}
	}
	return out.buf.Bytes(), nil
}
