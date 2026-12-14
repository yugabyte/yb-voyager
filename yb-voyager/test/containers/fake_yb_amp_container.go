package testcontainers

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/testcontainers/testcontainers-go"
)

const fakeYugabyteDBAmpPGVersion = "19"

//go:embed fake_yb_amp/Dockerfile fake_yb_amp/Makefile fake_yb_amp/yb_amp_test_marker.c
var fakeYugabyteDBAmpBuildContext embed.FS

// useFakeYugabyteDBAmpImage turns a PostgreSQL container request into one for the fake AMP image. The
// build context is written out because tests run from each package's directory, not the repo root.
func useFakeYugabyteDBAmpImage(req *testcontainers.ContainerRequest) (contextDir string, err error) {
	contextDir, err = os.MkdirTemp("", "fake_yb_amp")
	if err != nil {
		return "", fmt.Errorf("create build context dir for the fake yb-amp image: %w", err)
	}
	err = fs.WalkDir(fakeYugabyteDBAmpBuildContext, "fake_yb_amp", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := fakeYugabyteDBAmpBuildContext.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(contextDir, filepath.Base(path)), content, 0644)
	})
	if err != nil {
		return contextDir, fmt.Errorf("write build context for the fake yb-amp image: %w", err)
	}

	req.Image = ""
	req.FromDockerfile = testcontainers.FromDockerfile{
		Context:       contextDir,
		Repo:          "voyager-fake-yb-amp",
		Tag:           fakeYugabyteDBAmpPGVersion,
		KeepImage:     true,
		PrintBuildLog: true,
	}
	if len(req.Cmd) == 0 {
		req.Cmd = []string{"postgres"}
	}
	req.Cmd = append(req.Cmd, "-c", "shared_preload_libraries=yb_amp_test_marker")
	return contextDir, nil
}
