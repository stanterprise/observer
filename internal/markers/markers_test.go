package markers

import (
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  []Marker
		bad   int
	}{
		{"", []Marker{}, 0},
		{", ,", []Marker{}, 0},
		{"nightly", []Marker{{"nightly", ""}}, 0},
		{"nightly,regression", []Marker{{"nightly", ""}, {"regression", ""}}, 0},
		{"product=listings", []Marker{{"product", "listings"}}, 0},
		{"nightly,product=listings", []Marker{{"nightly", ""}, {"product", "listings"}}, 0},
		{"product=listings,product=search", []Marker{{"product", "listings"}, {"product", "search"}}, 0},
		{"build=00123,enabled=false", []Marker{{"build", "00123"}, {"enabled", "false"}}, 0},
		{"nightly=", []Marker{{"nightly", ""}}, 0},
		{" nightly , nightly= , product = listings ,product=listings", []Marker{{"nightly", ""}, {"product", "listings"}}, 0},
		{"=invalid,nightly, = ,x=a=b=c", []Marker{{"nightly", ""}, {"x", "a=b=c"}}, 2},
		{"Nightly,nightly,Product=A,Product=a", []Marker{{"Nightly", ""}, {"nightly", ""}, {"Product", "A"}, {"Product", "a"}}, 0},
		{"\u2003key\u2003=\u2003true\u2003", []Marker{{"key", "true"}}, 0},
		{"bad=\x00,good", []Marker{{"good", ""}}, 1},
		{`x="quoted",{"key":"value"}`, []Marker{{"x", `"quoted"`}, {`{"key":"value"}`, ""}}, 0},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, diagnostics := Parse(tc.input)
			if !reflect.DeepEqual(got, tc.want) || len(diagnostics) != tc.bad {
				t.Fatalf("Parse = %#v, %#v; want %#v, %d diagnostics", got, diagnostics, tc.want, tc.bad)
			}
		})
	}
}
