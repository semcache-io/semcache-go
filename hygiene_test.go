package semcache

import (
	"os"
	"strings"
	"testing"
)

func TestShouldHaveZeroExternalDependenciesInGoMod(t *testing.T) {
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
