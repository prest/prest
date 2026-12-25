package controllers

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPagingParamsReadOnlyByTemplate(t *testing.T) {
	t.Parallel()

	root, err := filepath.Abs("..")
	require.NoError(t, err)

	forbidden := []string{`"_page"`, `"_page_size"`}
	var scanned []string
	var offenders []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		top := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
		if d.IsDir() {
			switch top {
			case "template", "integration", ".git", ".loops", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		scanned = append(scanned, rel)
		for _, lit := range forbidden {
			if strings.Contains(string(raw), lit) {
				offenders = append(offenders, rel+" has "+lit)
			}
		}
		return nil
	})
	require.NoError(t, err)

	require.NotEmpty(t, scanned)
	require.Contains(t, scanned, filepath.Join("controllers", "table_read_filter.go"))
	require.Empty(t, offenders, "paging parameters must be read only through template.PageWindow")
}
