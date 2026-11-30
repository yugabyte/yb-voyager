//go:build unit

/*
Copyright (c) YugabyteDB, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package srcdb

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	gatherAssessmentMetadataDataDir = "data"
	gatherAssessmentMetadataDirName = "gather-assessment-metadata"
	appleDoublePrefix               = "._"
)

type archivedScript struct {
	content    string
	executable bool
}

// Release installs unpack the archive while local-source installs (and so all of CI) rsync the
// directory, so only this test notices when a script is edited without regenerating the archive.
func TestGatherAssessmentMetadataArchiveMatchesSourceDir(t *testing.T) {
	sourceScripts, err := readGatherAssessmentMetadataDir(filepath.Join(gatherAssessmentMetadataDataDir, gatherAssessmentMetadataDirName))
	require.NoError(t, err)
	require.NotEmpty(t, sourceScripts)

	archivePath := filepath.Join(gatherAssessmentMetadataDataDir, gatherAssessmentMetadataDirName+".tar.gz")
	archivedScripts, err := readGatherAssessmentMetadataArchive(archivePath)
	require.NoError(t, err)

	regenerateHint := fmt.Sprintf("%s is out of sync with %s/; regenerate it from %s with: COPYFILE_DISABLE=1 tar -czf %s.tar.gz %s",
		archivePath, gatherAssessmentMetadataDirName, gatherAssessmentMetadataDataDir, gatherAssessmentMetadataDirName, gatherAssessmentMetadataDirName)

	assert.ElementsMatch(t, lo.Keys(sourceScripts), lo.Keys(archivedScripts), regenerateHint)
	for name, sourceScript := range sourceScripts {
		archivedScript, ok := archivedScripts[name]
		if !ok {
			continue
		}
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, sourceScript.content, archivedScript.content, regenerateHint)
			assert.Equal(t, sourceScript.executable, archivedScript.executable, "executable bit differs; %s", regenerateHint)
		})
	}
}

func readGatherAssessmentMetadataDir(dir string) (map[string]archivedScript, error) {
	scripts := make(map[string]archivedScript)
	err := filepath.WalkDir(dir, func(filePath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || strings.HasPrefix(entry.Name(), appleDoublePrefix) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", filePath, err)
		}
		content, err := os.ReadFile(filePath)
		if err != nil {
			return fmt.Errorf("read %s: %w", filePath, err)
		}
		relPath, err := filepath.Rel(filepath.Dir(dir), filePath)
		if err != nil {
			return fmt.Errorf("relative path of %s: %w", filePath, err)
		}
		scripts[filepath.ToSlash(relPath)] = archivedScript{content: string(content), executable: info.Mode()&0o111 != 0}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", dir, err)
	}
	return scripts, nil
}

func readGatherAssessmentMetadataArchive(archivePath string) (map[string]archivedScript, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", archivePath, err)
	}
	defer file.Close()

	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return nil, fmt.Errorf("gunzip %s: %w", archivePath, err)
	}
	defer gzipReader.Close()

	scripts := make(map[string]archivedScript)
	tarReader := tar.NewReader(gzipReader)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return scripts, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", archivePath, err)
		}
		name := path.Clean(strings.TrimPrefix(header.Name, "./"))
		if header.Typeflag == tar.TypeDir || strings.HasPrefix(path.Base(name), appleDoublePrefix) {
			continue
		}
		if header.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("%s: entry %s has unexpected type %q", archivePath, header.Name, header.Typeflag)
		}
		content, err := io.ReadAll(tarReader)
		if err != nil {
			return nil, fmt.Errorf("read %s from %s: %w", header.Name, archivePath, err)
		}
		scripts[name] = archivedScript{content: string(content), executable: header.Mode&0o111 != 0}
	}
}
