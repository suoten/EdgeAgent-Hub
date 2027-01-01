package ota

import (
	"path/filepath"
	"testing"
)

func TestValidateNamePart(t *testing.T) {
	valid := []string{"resnet50", "model_v2", "a1.b2-c3_d4"}
	for _, v := range valid {
		if err := validateNamePart(v, "model_name"); err != nil {
			t.Errorf("valid %q rejected: %v", v, err)
		}
	}
	invalid := []string{"", ".", "..", "../evil", "a/b", "a\\b", "-leading-dash", "with space", "127-chars-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	for _, v := range invalid {
		if err := validateNamePart(v, "model_name"); err == nil {
			t.Errorf("invalid %q accepted", v)
		}
	}
}

func TestBuildModelFileNameTraversal(t *testing.T) {
	dir := "models/partition_a"
	valid, err := buildModelFileName(dir, "resnet50", "1.0.0")
	if err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}
	if valid != filepath.Join(dir, "resnet50_1.0.0.onnx") {
		t.Fatalf("unexpected path: %s", valid)
	}

	traversal := []struct{ name, ver string }{
		{"..", "1.0.0"},
		{"resnet", "../evil"},
		{"resnet/../../etc", "1.0.0"},
		{"resnet", ".."},
	}
	for _, tc := range traversal {
		if _, err := buildModelFileName(dir, tc.name, tc.ver); err == nil {
			t.Errorf("traversal accepted: name=%q ver=%q", tc.name, tc.ver)
		}
	}
}
