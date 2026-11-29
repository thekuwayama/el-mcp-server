package manufacturers

import (
	"slices"
	"strings"
	"testing"
)

func TestSearch(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  []string // codes expected in the results
	}{
		{"name substring", "ニチコン", []string{"00006C", "0000EB", "000102"}},
		{"code", "000005", []string{"000005"}},
		{"lowercase code", "00000b", []string{"00000B"}},
		{"surrounding whitespace", "　シャープ ", []string{"000005"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Search(tt.query)
			var gotCodes []string
			for _, m := range got {
				gotCodes = append(gotCodes, m.Code)
				if want := codes[m.Code]; m.Name != want {
					t.Errorf("%s: name = %q, want %q", m.Code, m.Name, want)
				}
			}
			for _, c := range tt.want {
				if !slices.Contains(gotCodes, c) {
					t.Errorf("Search(%q) codes = %v, want %s", tt.query, gotCodes, c)
				}
			}
			if !slices.IsSorted(gotCodes) {
				t.Errorf("Search(%q) codes = %v, want sorted", tt.query, gotCodes)
			}
		})
	}
}

func TestSearchNameSubstringOnly(t *testing.T) {
	for _, m := range Search("ニチコン") {
		if !strings.Contains(m.Name, "ニチコン") {
			t.Errorf("Search(ニチコン) returned %+v", m)
		}
	}
}

// TestSearchEnglishBrandDoesNotMatch documents that the list holds the
// official Japanese company names, so an English brand name finds nothing.
func TestSearchEnglishBrandDoesNotMatch(t *testing.T) {
	if got := Search("SHARP"); got != nil {
		t.Errorf("Search(SHARP) = %v, want nil", got)
	}
}

func TestSearchEmptyQuery(t *testing.T) {
	for _, q := range []string{"", "  ", "　"} {
		if got := Search(q); got != nil {
			t.Errorf("Search(%q) = %v, want nil", q, got)
		}
	}
}
