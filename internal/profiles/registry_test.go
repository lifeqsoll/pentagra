package profiles

import (
	"strings"
	"testing"
	"testing/fstest"

	"penta/internal/modules"
	builtinmodules "penta/modules"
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

func TestImplementedProfilesResolveOnlyImplementedApplicableModules(t *testing.T) {
	profileRegistry, err := LoadFS(builtinprofiles.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	moduleRegistry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range profileRegistry.List() {
		if profile.Status != StatusImplemented {
			t.Errorf("initial profile %q status = %q, want implemented", profile.ID, profile.Status)
		}
		resolved, err := moduleRegistry.Resolve(profile.Modules)
		if err != nil {
			t.Errorf("profile %q module resolution: %v", profile.ID, err)
			continue
		}
		for _, module := range resolved {
			if module.Status != modules.StatusImplemented {
				t.Errorf("profile %q includes nonimplemented module %q", profile.ID, module.ID)
			}
			applicable := false
			for _, id := range module.ApplicableProfiles {
				if id == profile.ID {
					applicable = true
				}
			}
			if !applicable {
				t.Errorf("module %q does not declare profile %q applicable", module.ID, profile.ID)
			}
		}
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

func TestProfileRegistryRejectsOversizedFile(t *testing.T) {
	data := profileYAML("bounded-profile") + "\n#" + strings.Repeat("x", int(maxProfileFileBytes))
	files := fstest.MapFS{"profile.yaml": {Data: []byte(data)}}
	if _, err := LoadFS(files); err == nil || !strings.Contains(err.Error(), "exceeds 1048576 bytes") {
		t.Fatalf("LoadFS() error = %v, want oversized-profile rejection", err)
	}
}

func TestBuiltInProfilesLoadFromEmbeddedYAML(t *testing.T) {
	registry, err := LoadFS(builtinprofiles.Builtins)
	if err != nil {
		t.Fatalf("LoadFS(builtins) error = %v", err)
	}
	profiles := registry.List()
	if len(profiles) != 19 {
		t.Fatalf("built-in profile count = %d, want 19 profiles", len(profiles))
	}
	want := map[string]bool{
		"https-landing": true, "web-application": true, "rest-api": true, "blackbox-full": true,
		"linux-vps": true, "dns-server": true, "postgresql": true,
		"internal-network": true, "network-service-audit": true,
		"vpn": true, "proxy-infrastructure": true, "proxy-vpn": true,
		"passive-attack-surface": true, "mail-security": true, "mysql": true, "mongodb": true,
		"search-api": true, "docker-api": true, "kubernetes-api": true,
	}
	for _, profile := range profiles {
		if !want[profile.ID] {
			t.Errorf("unexpected built-in profile %q", profile.ID)
		}
		delete(want, profile.ID)
	}
	for id := range want {
		t.Errorf("built-in profile %q is missing", id)
	}
}

func profileYAML(id string) string {
	return "id: " + id + "\nname: Example\ndescription: Example profile.\ncategory: web\nstatus: planned\nmodules: [dns-inventory]\n"
}
