package server

import (
	"os"
	"path/filepath"
	"testing"
)

// aria2 cancels an add with "file already exists ... but a control file
// does not exist" when a killed run left the output behind unresumable.
// staleAria2Orphan must flag exactly that leftover: file present, no
// .aria2 control file, size off the expected total.
func TestStaleAria2Orphan(t *testing.T) {
	dir := t.TempDir()
	partial := filepath.Join(dir, "Show.S01E02.mkv")
	if err := os.WriteFile(partial, make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	const total = int64(9_836_197_822)

	if orphan, sz := staleAria2Orphan(partial, total); !orphan || sz != 1024 {
		t.Fatalf("partial leftover: orphan=%v size=%d, want orphan=true size=1024", orphan, sz)
	}
	// Matching size: assume complete, leave it to aria2's refusal.
	if orphan, _ := staleAria2Orphan(partial, 1024); orphan {
		t.Fatal("size-matching file must not be treated as an orphan")
	}
	// Unknown expected size: never auto-delete.
	if orphan, _ := staleAria2Orphan(partial, 0); orphan {
		t.Fatal("unknown expected size must not be treated as an orphan")
	}
	// A resumable download (control file present) is never an orphan.
	if err := os.WriteFile(partial+".aria2", []byte("ctrl"), 0o644); err != nil {
		t.Fatal(err)
	}
	if orphan, _ := staleAria2Orphan(partial, total); orphan {
		t.Fatal("control file present: resumable, not an orphan")
	}
	// Missing file: nothing to clean.
	if orphan, _ := staleAria2Orphan(filepath.Join(dir, "nope.mkv"), total); orphan {
		t.Fatal("missing file must not be an orphan")
	}
}
