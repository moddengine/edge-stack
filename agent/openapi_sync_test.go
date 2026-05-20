package main

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestOpenAPISync_ExpectedMethods(t *testing.T) {
	t.Helper()

	specMethods := openAPIMethods(t, "openapi.yaml")
	expected := codeRouteMethods()

	if len(specMethods) != len(expected) {
		t.Fatalf("openapi path count mismatch: got %d, want %d", len(specMethods), len(expected))
	}

	for path, wantMethods := range expected {
		gotMethods, ok := specMethods[path]
		if !ok {
			t.Fatalf("missing path in openapi: %s", path)
		}

		slices.Sort(wantMethods)
		slices.Sort(gotMethods)
		if !slices.Equal(gotMethods, wantMethods) {
			t.Fatalf("method mismatch for %s: got %v, want %v", path, gotMethods, wantMethods)
		}
	}
}

func codeRouteMethods() map[string][]string {
	methodsByPath := make(map[string][]string, len(apiRoutes()))

	for _, route := range apiRoutes() {
		for _, method := range route.Methods {
			methodsByPath[route.Path] = append(methodsByPath[route.Path], strings.ToLower(method))
		}
	}

	return methodsByPath
}

func openAPIMethods(t *testing.T, fileName string) map[string][]string {
	t.Helper()

	f, err := os.Open(filepath.Clean(fileName))
	if err != nil {
		t.Fatalf("open openapi file: %v", err)
	}
	defer func() {
		_ = f.Close()
	}()

	allowed := map[string]struct{}{
		"get":     {},
		"post":    {},
		"put":     {},
		"patch":   {},
		"delete":  {},
		"head":    {},
		"options": {},
		"trace":   {},
	}

	paths := make(map[string][]string)
	s := bufio.NewScanner(f)
	inPaths := false
	var currentPath string

	for s.Scan() {
		line := strings.TrimRight(s.Text(), "\r")

		if !inPaths {
			if line == "paths:" {
				inPaths = true
			}
			continue
		}

		if strings.TrimSpace(line) == "" {
			continue
		}
		if !strings.HasPrefix(line, "  ") {
			break
		}

		trimmed := strings.TrimSpace(line)

		if strings.HasPrefix(line, "  /") && strings.HasSuffix(trimmed, ":") {
			currentPath = strings.TrimSuffix(strings.TrimSpace(line), ":")
			paths[currentPath] = nil
			continue
		}

		if strings.HasPrefix(line, "    ") && strings.HasSuffix(trimmed, ":") && currentPath != "" {
			method := strings.TrimSuffix(trimmed, ":")
			if _, ok := allowed[method]; ok {
				paths[currentPath] = append(paths[currentPath], method)
			}
		}
	}

	if err := s.Err(); err != nil {
		t.Fatalf("scan openapi file: %v", err)
	}

	return paths
}
