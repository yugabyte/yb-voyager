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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	gatherAssessmentMetadataDataDir = "data"
	gatherAssessmentMetadataDirName = "gather-assessment-metadata"
)

type archiveEntry struct {
	isDir      bool
	content    string
	executable bool
}

// Release installs unpack the archive while local-source installs (and so all of CI) rsync the
// directory, so only this test notices when a script is edited without regenerating the archive.
func TestGatherAssessmentMetadataArchiveMatchesSourceDir(t *testing.T) {
	sourceEntries, err := readGatherAssessmentMetadataDir(filepath.Join(gatherAssessmentMetadataDataDir, gatherAssessmentMetadataDirName))
	require.NoError(t, err)
	require.NotEmpty(t, sourceEntries)

	archivePath := filepath.Join(gatherAssessmentMetadataDataDir, gatherAssessmentMetadataDirName+".tar.gz")
	archivedEntries, err := readGatherAssessmentMetadataArchive(archivePath)
	require.NoError(t, err)

	regenerateHint := fmt.Sprintf("%s is out of sync with %s/; regenerate it from %s with: COPYFILE_DISABLE=1 tar -czf %s.tar.gz %s",
		archivePath, gatherAssessmentMetadataDirName, gatherAssessmentMetadataDataDir, gatherAssessmentMetadataDirName, gatherAssessmentMetadataDirName)

	for name := range archivedEntries {
		_, ok := sourceEntries[name]
		assert.True(t, ok, "archive entry %s is not in %s/; %s", name, gatherAssessmentMetadataDirName, regenerateHint)
	}
	for name, sourceEntry := range sourceEntries {
		t.Run(name, func(t *testing.T) {
			archivedEntry, ok := archivedEntries[name]
			require.True(t, ok, "%s is missing from the archive; %s", name, regenerateHint)
			assert.Equal(t, sourceEntry.isDir, archivedEntry.isDir, "entry type differs; %s", regenerateHint)
			assert.Equal(t, sourceEntry.content, archivedEntry.content, regenerateHint)
			assert.Equal(t, sourceEntry.executable, archivedEntry.executable, "executable bit differs; %s", regenerateHint)
		})
	}
}

func readGatherAssessmentMetadataDir(dir string) (map[string]archiveEntry, error) {
	entries := make(map[string]archiveEntry)
	err := filepath.WalkDir(dir, func(filePath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(filepath.Dir(dir), filePath)
		if err != nil {
			return fmt.Errorf("relative path of %s: %w", filePath, err)
		}
		name := filepath.ToSlash(relPath)
		if entry.IsDir() {
			entries[name] = archiveEntry{isDir: true}
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%s has unexpected type %s", filePath, entry.Type())
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", filePath, err)
		}
		content, err := os.ReadFile(filePath)
		if err != nil {
			return fmt.Errorf("read %s: %w", filePath, err)
		}
		entries[name] = archiveEntry{content: string(content), executable: info.Mode()&0o111 != 0}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", dir, err)
	}
	return entries, nil
}

func readGatherAssessmentMetadataArchive(archivePath string) (map[string]archiveEntry, error) {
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

	entries := make(map[string]archiveEntry)
	tarReader := tar.NewReader(gzipReader)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", archivePath, err)
		}
		name := path.Clean(strings.TrimPrefix(header.Name, "./"))
		if _, ok := entries[name]; ok {
			return nil, fmt.Errorf("%s: duplicate entry %s", archivePath, header.Name)
		}
		if header.Typeflag == tar.TypeDir {
			entries[name] = archiveEntry{isDir: true}
			continue
		}
		if header.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("%s: entry %s has unexpected type %q", archivePath, header.Name, header.Typeflag)
		}
		content, err := io.ReadAll(tarReader)
		if err != nil {
			return nil, fmt.Errorf("read %s from %s: %w", header.Name, archivePath, err)
		}
		entries[name] = archiveEntry{content: string(content), executable: header.Mode&0o111 != 0}
	}
}
