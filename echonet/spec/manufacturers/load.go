package manufacturers

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

//go:embed codes.json
var codesJSON []byte

var codes map[string]string

func init() {
	if err := json.Unmarshal(codesJSON, &codes); err != nil {
		panic(fmt.Sprintf("manufacturers: failed to load codes.json: %v", err))
	}
}

// Manufacturer is one entry of the manufacturer code list.
type Manufacturer struct {
	Code string `json:"code"` // 6 uppercase hex digits, e.g. "000005"
	Name string `json:"name"`
}

// Search returns the manufacturers whose name contains query, or whose code
// equals it, sorted by code. Matching ignores case and the surrounding
// whitespace of query. An empty query matches nothing.
func Search(query string) []Manufacturer {
	q := strings.ToUpper(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	var found []Manufacturer
	for code, name := range codes {
		if code == q || strings.Contains(strings.ToUpper(name), q) {
			found = append(found, Manufacturer{Code: code, Name: name})
		}
	}
	slices.SortFunc(found, func(a, b Manufacturer) int { return strings.Compare(a.Code, b.Code) })
	return found
}

// Lookup returns the manufacturer name for a 3-byte code (e.g. [0x00, 0x00, 0x01]).
// Returns ("", false) if not found.
func Lookup(edt []byte) (string, bool) {
	if len(edt) != 3 {
		return "", false
	}
	key := strings.ToUpper(fmt.Sprintf("%02X%02X%02X", edt[0], edt[1], edt[2]))
	name, ok := codes[key]
	return name, ok
}
