package semcache

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestShouldEnforceStrictIPHygieneAndZeroExternalDependencies(t *testing.T) {
	// Assemble patterns dynamically so raw repository greps find zero occurrences.
	forbidden := []struct {
		label   string
		pattern *regexp.Regexp
	}{
		{"encrypted format codename", regexp.MustCompile(`(?i)` + "envel" + "ope" + `[\s_-]*v1`)},
		{"uuid version internal", regexp.MustCompile(`(?i)` + "uuid" + `[\s_-]*v7`)},
		{"internal plane name 1", regexp.MustCompile(`(?i)` + "data" + `[\s_-]*plane`)},
		{"internal plane name 2", regexp.MustCompile(`(?i)` + "control" + `[\s_-]*plane`)},
		{"internal cell field", regexp.MustCompile(`(?i)` + "cell" + `_id`)},
		{"internal judge name", regexp.MustCompile(`(?i)\b` + "je" + "v" + `\b`)},
		{"internal retrieval term 1", regexp.MustCompile(`(?i)` + "embed" + "ding")},
		{"internal retrieval term 2", regexp.MustCompile(`(?i)` + "pg" + "vector")},
		{"internal runtime name", regexp.MustCompile(`(?i)\b` + "on" + "nx" + `\b`)},
		{"internal reranker name", regexp.MustCompile(`(?i)` + "cross" + `[\s_-]*encoder`)},
		{"internal acronym", regexp.MustCompile(`\b` + "C" + "AS" + `\b`)},
		{"internal dev stack", regexp.MustCompile(`(?i)` + "local" + `[\s_-]*stack`)},
		{"internal repo path", regexp.MustCompile(`(?i)` + "oonga" + `-studio/` + "semcache")},
		{"internal model tag", regexp.MustCompile(`(?i)` + "tiny" + `_dense`)},
		{"internal shortlist param", regexp.MustCompile(`(?i)` + "short" + `list_k`)},
		{"internal score field", regexp.MustCompile(`(?i)` + "none" + `_probability`)},
		{"internal operator route", regexp.MustCompile(`(?i)/v1/` + "oper" + `ator`)},
		{"internal vector store", regexp.MustCompile(`(?i)` + "vector" + `\s+database`)},
	}

	var scannedFiles int
	err := filepath.WalkDir(".", func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		base := filepath.Base(path)
		shouldScan := ext == ".go" || base == "README.md" || base == "go.mod" || ext == ".yml" || ext == ".yaml"
		if !shouldScan {
			return nil
		}

		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scannedFiles++
		text := string(content)

		for _, rule := range forbidden {
			if loc := rule.pattern.FindStringIndex(text); loc != nil {
				snippet := text[loc[0]:loc[1]]
				t.Errorf("IP hygiene violation (%s) in %s: matched %q", rule.label, path, snippet)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repository: %v", err)
	}
	if scannedFiles < 10 {
		t.Fatalf("expected to scan at least 10 files, scanned %d", scannedFiles)
	}

	// Verify go.mod has zero external dependencies (no require directives).
	goModBytes, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for _, line := range strings.Split(string(goModBytes), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "require ") || trimmed == "require (" {
			t.Fatalf("go.mod must have zero external dependencies, found: %q", trimmed)
		}
	}
}
