package markers

import (
	"fmt"
	"strings"
)

type Marker struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type Diagnostic struct {
	Token  int
	Reason string
}

func Normalize(marker Marker) (Marker, error) {
	marker.Key = strings.TrimSpace(marker.Key)
	marker.Value = strings.TrimSpace(marker.Value)
	if marker.Key == "" {
		return Marker{}, fmt.Errorf("marker key is required")
	}
	if strings.ContainsRune(marker.Key, 0) || strings.ContainsRune(marker.Value, 0) {
		return Marker{}, fmt.Errorf("marker cannot contain a null character")
	}
	return marker, nil
}

func Parse(input string) ([]Marker, []Diagnostic) {
	result := make([]Marker, 0)
	var diagnostics []Diagnostic
	seen := make(map[Marker]bool)
	for index, token := range strings.Split(input, ",") {
		if strings.TrimSpace(token) == "" {
			continue
		}
		key, value, _ := strings.Cut(token, "=")
		marker, err := Normalize(Marker{Key: key, Value: value})
		if err != nil {
			diagnostics = append(diagnostics, Diagnostic{Token: index + 1, Reason: err.Error()})
			continue
		}
		if !seen[marker] {
			seen[marker] = true
			result = append(result, marker)
		}
	}
	return result, diagnostics
}
