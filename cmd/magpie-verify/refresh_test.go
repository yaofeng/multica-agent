package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefreshModelsTrimsAndClonesFixture(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.json")
	dest := filepath.Join(dir, "models.json")
	long := strings.Repeat("a", 121)
	input := `{"models":[{"beta":2,"slug":"x","display_name":"X","priority":7,"long":"` + long +
		`","unicode":"模型 🚀","nested":{"b":[1,{"k":"v"},"n"]},"n":12345678901234567890},` +
		`{"slug":"y","priority":45,"display_name":"Y"}]}`
	if err := os.WriteFile(source, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runRefreshModels(source, dest); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"models":[{"beta":2,"slug":"x","display_name":"X","priority":7,"long":"Fixture text (not used by tests).","unicode":"模型 🚀","nested":{"b":[1,{"k":"v"},"n"]},"n":12345678901234567890},{"beta":2,"slug":"user/custom-model","display_name":"User Custom","priority":46,"long":"Fixture text (not used by tests).","unicode":"模型 🚀","nested":{"b":[1,{"k":"v"},"n"]},"n":12345678901234567890}]}`
	if string(got) != want {
		t.Fatalf("unexpected output:\n got: %s\nwant: %s", got, want)
	}
	if strings.HasSuffix(string(got), "\n") {
		t.Fatal("compact fixture must not end with a newline")
	}
}

func TestRefreshModelsRejectsInvalidCatalogs(t *testing.T) {
	dir := t.TempDir()
	for _, input := range []string{`[]`, `{"models":[]}`, `{"models":[1]}`, `{not json`} {
		source := filepath.Join(dir, "source.json")
		dest := filepath.Join(dir, "dest.json")
		if err := os.WriteFile(source, []byte(input), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := runRefreshModels(source, dest); err == nil {
			t.Errorf("expected error for %q", input)
		}
	}
}
