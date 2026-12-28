package store

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateName(t *testing.T) {
	tests := []struct {
		name  string
		valid bool
	}{
		{"a", true},
		{"backup/objects/ab/cdef", true},
		{"荷物 その1/写真.jpg", true},
		{"...", true},
		{".hidden/..x", true},
		{`back\slash?#%2F`, true},
		{strings.Repeat("x", 1024), true},
		{strings.Repeat("x", 1025), false},
		{strings.Repeat("あ", 342), false}, // 1,026 bytes
		{"", false},
		{"/a", false},
		{"a/", false},
		{"a//b", false},
		{".", false},
		{"a/./b", false},
		{"../a", false},
		{"a/..", false},
		{"a\x00b", false},
		{"a\nb", false},
		{"a\x7fb", false},
		{"a\u0085b", false},
		{"a\xffb", false},
	}
	for _, tt := range tests {
		err := ValidateName(tt.name)
		if tt.valid && err != nil {
			t.Errorf("%.20q: %v", tt.name, err)
		}
		if !tt.valid && !errors.Is(err, ErrInvalidName) {
			t.Errorf("%.20q: got %v, want ErrInvalidName", tt.name, err)
		}
	}
}
