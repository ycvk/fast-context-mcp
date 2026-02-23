package search

import (
	"path/filepath"
	"testing"
)

func TestToolExecutorCollectFromRGOutput(t *testing.T) {
	projectRoot := t.TempDir()
	executor := NewToolExecutor(projectRoot)

	executor.collectFromRGOutput("/codebase/a.go:10:foo\n/codebase/a.go:12:bar\n/codebase/b.go:3:baz\n")
	files := executor.CollectedFiles(10)
	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}

	if files[0].Path != "a.go" {
		t.Fatalf("unexpected first path: %s", files[0].Path)
	}
	if files[0].FullPath != filepath.Join(projectRoot, "a.go") {
		t.Fatalf("unexpected first full path: %s", files[0].FullPath)
	}
	if len(files[0].Ranges) != 2 || files[0].Ranges[0] != [2]int{10, 10} || files[0].Ranges[1] != [2]int{12, 12} {
		t.Fatalf("unexpected first ranges: %#v", files[0].Ranges)
	}

	if files[1].Path != "b.go" {
		t.Fatalf("unexpected second path: %s", files[1].Path)
	}
	if len(files[1].Ranges) != 1 || files[1].Ranges[0] != [2]int{3, 3} {
		t.Fatalf("unexpected second ranges: %#v", files[1].Ranges)
	}
}

func TestToolExecutorCollectedFilesRespectsMaxResults(t *testing.T) {
	projectRoot := t.TempDir()
	executor := NewToolExecutor(projectRoot)
	executor.addFileRange("/codebase/a.go", 1, 2)
	executor.addFileRange("/codebase/b.go", 3, 4)
	executor.addFileRange("/codebase/c.go", 5, 6)

	files := executor.CollectedFiles(2)
	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}
	if files[0].Path != "a.go" || files[1].Path != "b.go" {
		t.Fatalf("unexpected file order: %#v", files)
	}
}

func TestMergeRangesMergesOverlapAndAdjacency(t *testing.T) {
	input := [][2]int{
		{20, 22},
		{10, 12},
		{12, 14},
		{30, 30},
		{31, 35},
	}
	merged := mergeRanges(input)
	if len(merged) != 3 {
		t.Fatalf("expected 3 ranges, got %d", len(merged))
	}
	if merged[0] != [2]int{10, 14} {
		t.Fatalf("unexpected first merged range: %#v", merged[0])
	}
	if merged[1] != [2]int{20, 22} {
		t.Fatalf("unexpected second merged range: %#v", merged[1])
	}
	if merged[2] != [2]int{30, 35} {
		t.Fatalf("unexpected third merged range: %#v", merged[2])
	}
}
