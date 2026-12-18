package config

import (
	"os"
	"testing"
)

func TestRentalMemoryGBRoundTrip(t *testing.T) {
	t.Setenv(ConfigDirEnv, t.TempDir())
	if RentalMemoryGB() != 0 {
		t.Fatal("no file must read as no ceiling")
	}
	if err := SetRentalMemoryGB(52); err != nil || RentalMemoryGB() != 52 {
		t.Fatalf("set 52: %v, read %d", err, RentalMemoryGB())
	}
	if fi, err := os.Stat(RentalMemoryPath()); err != nil || (fi.Mode().Perm()&0077 != 0 && os.PathSeparator == '/') {
		t.Fatalf("file mode: %v %v", fi, err)
	}
	if err := SetRentalMemoryGB(MaxRentalMemoryGB + 1); err == nil || RentalMemoryGB() != 52 {
		t.Fatal("an absurd size must be refused and leave the old one")
	}
	if err := SetRentalMemoryGB(0); err != nil || RentalMemoryGB() != 0 {
		t.Fatal("0 must forget it")
	}
	if err := SetRentalMemoryGB(0); err != nil {
		t.Fatal("forgetting twice is fine")
	}
	for _, junk := range []string{`{"rental_memory_gb": -5}`, `{"rental_memory_gb": "52"}`, `not json`, `{"rental_memory_gb": 99999999}`} {
		if err := os.WriteFile(RentalMemoryPath(), []byte(junk), 0600); err != nil {
			t.Fatal(err)
		}
		if got := RentalMemoryGB(); got != 0 {
			t.Errorf("%s read as %d, want 0", junk, got)
		}
	}
}
