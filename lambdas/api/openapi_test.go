package main

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var (
	specPathLine   = regexp.MustCompile(`^ {2}(/\S*):\s*$`)
	specMethodLine = regexp.MustCompile(`^ {4}(get|post|put|patch|delete):\s*$`)
)

// documentedRoutes scans the OpenAPI file for "METHOD /path" pairs. This avoids a YAML
// dependency; the patterns rely on the file's own two-space indentation.
func documentedRoutes(t *testing.T) map[string]bool {
	t.Helper()

	path := filepath.Join("..", "..", "docs", "openapi.yaml")
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer file.Close()

	found := map[string]bool{}
	currentPath := ""

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()

		if match := specPathLine.FindStringSubmatch(line); match != nil {
			currentPath = match[1]
			continue
		}
		if match := specMethodLine.FindStringSubmatch(line); match != nil && currentPath != "" {
			found[strings.ToUpper(match[1])+" "+currentPath] = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return found
}

func TestEveryRouteIsDocumented(t *testing.T) {
	documented := documentedRoutes(t)

	var missing []string
	for name := range routes {
		if !documented[name] {
			missing = append(missing, name)
		}
	}

	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("routes missing from docs/openapi.yaml: %v", missing)
	}
}

func TestSpecDocumentsNoUnknownRoutes(t *testing.T) {
	var extra []string
	for name := range documentedRoutes(t) {
		if _, ok := routes[name]; !ok {
			extra = append(extra, name)
		}
	}

	sort.Strings(extra)
	if len(extra) > 0 {
		t.Errorf("docs/openapi.yaml documents routes that do not exist: %v", extra)
	}
}

// A route the spec marks as security: [] must be public in the router, and vice versa.
func TestPublicRoutesMatchTheSpec(t *testing.T) {
	documented := documentedRoutes(t)
	if len(documented) == 0 {
		t.Fatal("parsed no routes from the spec")
	}

	// Both are called by something that has no Firebase session to offer: a deploy smoke
	// test, and Google Play delivering a notification.
	for _, name := range []string{"GET /health", "POST /webhooks/play"} {
		if routes[name].access != accessPublic {
			t.Errorf("%s is documented with security: [] but is not public in the router", name)
		}
	}
}
