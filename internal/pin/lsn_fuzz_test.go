package pin

import "testing"

// Whatever ParseLSN accepts prints and parses back to the same position.
func FuzzParseLSN(f *testing.F) {
	for _, s := range []string{"0/0", "16/B374D848", "FFFFFFFF/FFFFFFFF", "", "/", "1/", "g/1", "1/2/3", " 1/2", "+1/2", "100000000/0"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		v, err := ParseLSN(s)
		if err != nil {
			return
		}
		back, err := ParseLSN(v.String())
		if err != nil || back != v {
			t.Fatalf("%q parsed to %d, printed as %q, which parsed to %d, %v", s, v, v.String(), back, err)
		}
	})
}
