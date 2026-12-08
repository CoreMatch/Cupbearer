package config

import "testing"

func TestValidateNodeUpstream(t *testing.T) {
	for _, tt := range []struct {
		name     string
		role     string
		upstream string
		wantErr  bool
	}{
		{name: "root without upstream", role: "root"},
		{name: "root with upstream", role: "root", upstream: "https://parent.example", wantErr: true},
		{name: "mirror without upstream", role: "mirror", wantErr: true},
		{name: "mirror with upstream", role: "mirror", upstream: "https://parent.example:2780/distribution"},
		{name: "mirror with relative URL", role: "mirror", upstream: "parent.example", wantErr: true},
		{name: "mirror with URL credentials", role: "mirror", upstream: "https://user:pass@parent.example", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Node:   NodeConfig{Role: tt.role, DataDir: t.TempDir()},
				Mirror: MirrorConfig{UpstreamBaseURL: tt.upstream},
			}
			if err := cfg.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("Validate() = %v, want error: %v", err, tt.wantErr)
			}
		})
	}
}
