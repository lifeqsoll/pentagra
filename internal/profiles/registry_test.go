package profiles

import (
	"testing"
	"testing/fstest"

	builtinprofiles "penta/profiles"
)

func TestProfileRegistryLoadsAndListsProfiles(t *testing.T) {
	files := fstest.MapFS{
		"profiles/web/https.yaml": {Data: []byte(`id: https-landing
name: HTTPS Landing
description: Read-only HTTPS inventory profile.
category: web
status: planned
modules: [dns-inventory, tls-audit]
`)},
		"profiles/databases/postgres.yaml": {Data: []byte(`id: postgresql
name: PostgreSQL
description: Read-only PostgreSQL inventory profile.
category: database
status: planned
modules: [postgres-inventory]
`)},
	}
	registry, err := LoadFS(files)
	if err != nil {
		t.Fatalf("LoadFS() error = %v", err)
	}
	listed := registry.List()
	if len(listed) != 2 || listed[0].ID != "https-landing" || listed[1].ID != "postgresql" {
		t.Fatalf("List() = %#v, want stable profile order", listed)
	}
	profile, ok := registry.Get("https-landing")
	if !ok || profile.Status != StatusPlanned || len(profile.Modules) != 2 {
		t.Fatalf("Get(https-landing) = %#v, %v", profile, ok)
	}
}

func TestProfileRegistryRejectsDuplicateAndUnknownFields(t *testing.T) {
	t.Run("duplicate id", func(t *testing.T) {
		files := fstest.MapFS{
			"a.yaml": {Data: []byte(profileYAML("https-landing"))},
			"b.yaml": {Data: []byte(profileYAML("https-landing"))},
		}
		if _, err := LoadFS(files); err == nil {
			t.Fatal("LoadFS() accepted duplicate profile IDs")
		}
	})
	t.Run("unknown field", func(t *testing.T) {
		files := fstest.MapFS{"a.yaml": {Data: []byte(profileYAML("https-landing") + "\nunknown_field: true\n")}}
		if _, err := LoadFS(files); err == nil {
			t.Fatal("LoadFS() accepted an unknown profile field")
		}
	})
}

func TestBuiltInProfilesLoadFromEmbeddedYAML(t *testing.T) {
	registry, err := LoadFS(builtinprofiles.Builtins)
	if err != nil {
		t.Fatalf("LoadFS(builtins) error = %v", err)
	}
	profiles := registry.List()
	if len(profiles) != 2 {
		t.Fatalf("built-in profile count = %d, want 2", len(profiles))
	}
	for _, profile := range profiles {
		if profile.Status != StatusPlanned {
			t.Errorf("built-in profile %q status = %q, want planned", profile.ID, profile.Status)
		}
	}
}

func profileYAML(id string) string {
	return "id: " + id + "\nname: Example\ndescription: Example profile.\ncategory: web\nstatus: planned\nmodules: [dns-inventory]\n"
}
