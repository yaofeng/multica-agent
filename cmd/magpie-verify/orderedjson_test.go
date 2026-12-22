package main

import "testing"

func TestDecodeOrderedJSONRejectsDuplicateKeys(t *testing.T) {
	cases := []string{
		`{"a": 1, "a": 2}`,
		`{"outer": {"x": 1, "x": 2}}`,
	}
	for _, input := range cases {
		if _, err := decodeOrderedJSON([]byte(input)); err == nil {
			t.Errorf("decodeOrderedJSON accepted duplicate key in %s", input)
		}
	}
}
