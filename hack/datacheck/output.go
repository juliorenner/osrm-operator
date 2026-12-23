package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

// writeEntries writes one region per line, sorted by key, so a regeneration diffs
// line by line.
func writeEntries(path string, entries map[string]entry) error {
	var buf bytes.Buffer
	buf.WriteString("{\n")
	keys := slices.Sorted(maps.Keys(entries))
	for i, k := range keys {
		line, err := json.Marshal(entries[k])
		if err != nil {
			return err
		}
		sep := ","
		if i == len(keys)-1 {
			sep = ""
		}
		fmt.Fprintf(&buf, "  %q: %s%s\n", k, line, sep)
	}
	buf.WriteString("}\n")
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

func printSummary(total int, entries map[string]entry, dropped map[string]string) {
	byDepth := map[int]int{}
	for k := range entries {
		byDepth[strings.Count(k, "/")+1]++
	}
	fmt.Fprintf(os.Stderr, "\n%d regions, %d covered, %d dropped\n", total, len(entries), len(dropped))
	for _, d := range slices.Sorted(maps.Keys(byDepth)) {
		fmt.Fprintf(os.Stderr, "  covered at path depth %d: %d\n", d, byDepth[d])
	}
	for _, k := range slices.Sorted(maps.Keys(dropped)) {
		fmt.Fprintf(os.Stderr, "  dropped %s: %s\n", k, dropped[k])
	}
}
