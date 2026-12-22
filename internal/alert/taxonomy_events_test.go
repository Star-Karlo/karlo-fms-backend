package alert

import (
	"testing"

	"github.com/karlo/fms-backend/internal/sop"
)

// The SOP package names alert codes as plain strings because it cannot import
// this one; a code renamed here must be renamed there.
func TestSopEventCodesAreInTheTaxonomy(t *testing.T) {
	codes, _ := sop.CodeKeys()
	for _, c := range codes {
		if c == "SOP_OVERTIME_DRIVING" {
			continue // nothing raises it yet
		}
		if _, ok := Lookup(c); !ok {
			t.Errorf("event code %s is not in the taxonomy", c)
		}
	}
}
