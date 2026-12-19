package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestParseNumber(t *testing.T) {
	for s, want := range map[string]int{"0": 0, "010": 10, "255": 255, "0xff": 255, "0XfF": 255, "$ff": 255} {
		if got, err := parseNumber("byte", s, 255); err != nil || got != want {
			t.Errorf("%q: got %d, %v", s, got, err)
		}
	}
	for _, s := range []string{"", "$", "0x", "ff", "-1", "256", "0x100", "99999999999"} {
		if got, err := parseNumber("byte", s, 255); err == nil {
			t.Errorf("%q: got %d, want an error", s, got)
		}
	}
}

func TestHexDump(t *testing.T) {
	var out bytes.Buffer
	if err := hexDump(&out, 0xc000, []byte("ABCDEFGHIJKLMNOP\x00z")); err != nil {
		t.Fatal(err)
	}
	want := "c000  41 42 43 44 45 46 47 48 49 4a 4b 4c 4d 4e 4f 50  ABCDEFGHIJKLMNOP\n" +
		"c010  00 7a                                            .z\n"
	if out.String() != want {
		t.Errorf("got:\n%swant:\n%s", out.String(), want)
	}
}

func TestInput(t *testing.T) {
	if got, err := input("", []string{"1", "$ff"}, nil); err != nil || !bytes.Equal(got, []byte{1, 0xff}) {
		t.Errorf("arguments: % x, %v", got, err)
	}
	if got, err := input("-", nil, strings.NewReader("hi")); err != nil || string(got) != "hi" {
		t.Errorf("stdin: %q, %v", got, err)
	}
}

// Invalid command lines are rejected before connecting.
func TestUsageErrors(t *testing.T) {
	for args, want := range map[string]string{
		"":                       "missing command",
		"peek 1":                 "unknown command",
		"get":                    "needs an address",
		"get 1 2 3":              "needs an address",
		"get 0x10000":            "out of range",
		"get 1 --file x":         "--file cannot",
		"set":                    "needs an address",
		"set 1":                  "either bytes or --file",
		"set 1 2 --file x":       "either bytes or --file",
		"set 1 2 --raw":          "--raw cannot",
		"set 1 256":              "out of range",
		"get 1 --memspace 12":    "invalid memspace",
		"get 1 --no-such-option": "unknown flag",
	} {
		err := run(t.Context(), strings.Fields(args), nil, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", args, err, want)
		}
	}
}
