package search

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func renderTree(rootPath string, maxDepth int, includeHidden bool) (string, error) {
	rootName := filepath.Base(rootPath)
	if rootName == "." || rootName == string(filepath.Separator) {
		rootName = rootPath
	}
	lines := []string{rootName}
	if err := walkTree(rootPath, "", 0, maxDepth, includeHidden, &lines); err != nil {
		return "", err
	}
	return strings.Join(lines, "\n"), nil
}

func walkTree(dirPath, prefix string, depth, maxDepth int, includeHidden bool, lines *[]string) error {
	if maxDepth > 0 && depth >= maxDepth {
		return nil
	}

	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return err
	}
	if !includeHidden {
		filtered := entries[:0]
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			filtered = append(filtered, entry)
		}
		entries = filtered
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	for i, entry := range entries {
		isLast := i == len(entries)-1
		connector := "├── "
		if isLast {
			connector = "└── "
		}
		*lines = append(*lines, prefix+connector+entry.Name())

		if !entry.IsDir() {
			continue
		}
		if maxDepth > 0 && depth+1 >= maxDepth {
			continue
		}

		childPrefix := prefix + "│   "
		if isLast {
			childPrefix = prefix + "    "
		}
		if err := walkTree(filepath.Join(dirPath, entry.Name()), childPrefix, depth+1, maxDepth, includeHidden, lines); err != nil {
			// Keep going even if one subtree cannot be read.
			continue
		}
	}
	return nil
}
