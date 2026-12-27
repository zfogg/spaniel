package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMakeDefaultBuildsAndRetainsDev(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("make", "-qp")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	output, err := cmd.Output()
	if err != nil {
		if status, ok := err.(*exec.ExitError); !ok || status.ExitCode() != 1 {
			t.Fatalf("inspect make database: %v", err)
		}
	}

	var (
		defaultGoal    string
		allPrereqs     []string
		hasAllTarget   bool
		hasBuildTarget bool
		hasDevTarget   bool
		devHasRecipe   bool
		inDevTarget    bool
		prevLine       string
	)
	phonyTargets := map[string]bool{}

	for _, rawLine := range strings.Split(string(output), "\n") {
		line := strings.TrimRight(rawLine, "\r")

		if inDevTarget {
			switch {
			case line == "":
				inDevTarget = false
			case strings.HasPrefix(line, "\t"):
				devHasRecipe = true
			case !strings.HasPrefix(line, "#"):
				inDevTarget = false
			}
		}

		isNotTarget := strings.TrimSpace(prevLine) == "# Not a target:"
		switch {
		case strings.HasPrefix(line, ".DEFAULT_GOAL :="):
			defaultGoal = strings.TrimSpace(strings.TrimPrefix(line, ".DEFAULT_GOAL :="))
		case strings.HasPrefix(line, ".PHONY:"):
			for _, target := range strings.Fields(strings.TrimPrefix(line, ".PHONY:")) {
				phonyTargets[target] = true
			}
		case strings.HasPrefix(line, "all:") && !isNotTarget:
			hasAllTarget = true
			allPrereqs = strings.Fields(strings.TrimPrefix(line, "all:"))
		case strings.HasPrefix(line, "build:") && !isNotTarget:
			hasBuildTarget = true
		case strings.HasPrefix(line, "dev:") && !isNotTarget:
			hasDevTarget = true
			inDevTarget = true
		}

		prevLine = line
	}

	if defaultGoal == "" {
		t.Fatal("make did not report a default target")
	}
	if defaultGoal != "all" {
		t.Fatalf("expected .DEFAULT_GOAL to be all, got %q", defaultGoal)
	}
	if !hasAllTarget || !slices.Contains(allPrereqs, "build") {
		t.Fatalf("expected default all target to depend on build, got prerequisites %v", allPrereqs)
	}
	if !hasBuildTarget {
		t.Fatal("make did not define build target")
	}
	if !hasDevTarget {
		t.Fatal("make did not retain explicit dev target")
	}
	if !phonyTargets["dev"] {
		t.Fatal("expected dev target to be phony")
	}
	if !devHasRecipe {
		t.Fatal("expected explicit dev target to define a recipe")
	}
}
