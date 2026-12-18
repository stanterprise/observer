package telemetry

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func readDoc(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile("doc.go")
	if err != nil {
		t.Fatal(err)
	}
	return string(src)
}

// TestDocumentedMetricsMatchTheCatalogue keeps the tables of doc.go in step
// with the metrics that the scrape tests verify: every metric is documented
// with its type and its labels, and nothing is documented that does not exist.
func TestDocumentedMetricsMatchTheCatalogue(t *testing.T) {
	type entry struct{ typ, labels string }
	documented := make(map[string]entry)
	for _, line := range strings.Split(readDoc(t), "\n") {
		rest, ok := strings.CutPrefix(line, "//\tobserver_")
		if !ok {
			continue
		}
		fields := strings.Fields("observer_" + rest)
		if len(fields) < 3 {
			t.Fatalf("malformed metric line in doc.go: %q", line)
		}
		name, labels, _ := strings.Cut(fields[0], "{")
		var names []string
		if labels = strings.TrimSuffix(labels, "}"); labels != "" {
			names = strings.Split(labels, ",")
			slices.Sort(names)
		}
		if _, dup := documented[name]; dup {
			t.Errorf("%s is documented twice", name)
		}
		documented[name] = entry{typ: fields[1], labels: strings.Join(names, ",")}
	}

	for _, m := range metricsCatalogue {
		got, ok := documented[m.name]
		if !ok {
			t.Errorf("%s is not documented in doc.go", m.name)
			continue
		}
		if want := strings.ToLower(m.typ.String()); got.typ != want {
			t.Errorf("%s is documented as a %s, want %s", m.name, got.typ, want)
		}
		if want := strings.Join(m.labels, ","); got.labels != want {
			t.Errorf("%s is documented with labels {%s}, want {%s}", m.name, got.labels, want)
		}
		delete(documented, m.name)
	}
	for name := range documented {
		t.Errorf("doc.go documents %s, which the package does not export", name)
	}
}

func TestDocumentedEnvironmentCoversEveryVariable(t *testing.T) {
	doc := readDoc(t)
	for _, name := range []string{
		envMetricsPort,
		envServiceName,
		envOTLPEndpoint,
		envOTLPMetricsEndpoint,
		envOTLPProtocol,
		envOTLPMetricsProtocol,
		envExportInterval,
	} {
		if !strings.Contains(doc, name) {
			t.Errorf("doc.go does not describe %s", name)
		}
	}
}
