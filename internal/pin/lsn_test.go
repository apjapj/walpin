package pin

import "testing"

func TestParseLSN(t *testing.T) {
	got, err := ParseLSN("16/B374D848")
	if err != nil || got != 0x16B374D848 {
		t.Fatalf("got %#x, %v", got, err)
	}
	for _, bad := range []string{"", "16", "x/1", "1/100000000"} {
		if _, err := ParseLSN(bad); err == nil {
			t.Errorf("ParseLSN(%q) succeeded", bad)
		}
	}
}
