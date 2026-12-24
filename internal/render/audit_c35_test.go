package render

import "testing"

// C-35: Width honours an explicit $COLUMNS, and without it asks
// the terminal (ioctl) before falling back to 80. In the test
// environment stdout is not a TTY, so the fallback is 80; on a
// real terminal terminalWidth returns the kernel-reported size.
func TestWidthColumnsAndFallback(t *testing.T) {
	t.Setenv("COLUMNS", "132")
	if got := Width(); got != 132 {
		t.Fatalf("Width with COLUMNS=132: %d", got)
	}
	t.Setenv("COLUMNS", "junk")
	if got := Width(); got <= 10 {
		t.Fatalf("Width with junk COLUMNS: %d", got)
	}
	t.Setenv("COLUMNS", "")
	if tw := terminalWidth(); tw == 0 {
		if got := Width(); got != 80 {
			t.Fatalf("Width fallback: %d, want 80", got)
		}
	} else if got := Width(); got != tw {
		t.Fatalf("Width = %d, terminalWidth = %d", got, tw)
	}
}
