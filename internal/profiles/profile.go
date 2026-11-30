package profiles

type Status string

const (
	StatusPlanned     Status = "planned"
	StatusImplemented Status = "implemented"
)

type Profile struct {
	ID          string   `yaml:"id"`
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Category    string   `yaml:"category"`
	Status      Status   `yaml:"status"`
	Modules     []string `yaml:"modules"`
	Tags        []string `yaml:"tags,omitempty"`
}

func cloneProfile(profile Profile) Profile {
	profile.Modules = append([]string(nil), profile.Modules...)
	profile.Tags = append([]string(nil), profile.Tags...)
	return profile
}
