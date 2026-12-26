package web

import (
	"fmt"
	"strings"

	"github.com/Miks221/tether-public/internal/shortcode"
)

// The phone and the Go resolver share app/shortcode-families.json. It is
// already in the embedded app directory; load it once so Parse and Resolve
// work in this process without a second copy of the table.
func init() {
	b, err := files.ReadFile("app/shortcode-families.json")
	if err != nil {
		panic(err)
	}
	if err := shortcode.Load(b); err != nil {
		panic(err)
	}
}

// ReadApp returns one embedded file from the app directory, for example
// shortcode-families.json. name is a single path segment.
func ReadApp(name string) ([]byte, error) {
	if name == "" || strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.HasPrefix(name, ".") {
		return nil, fmt.Errorf("web: app file %q", name)
	}
	b, err := files.ReadFile("app/" + name)
	if err != nil {
		return nil, fmt.Errorf("web: app file %q: %w", name, err)
	}
	return b, nil
}
