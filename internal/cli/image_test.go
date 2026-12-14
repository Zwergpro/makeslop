package cli

import (
	"errors"
	"strings"
	"testing"
)

func TestResolveImage(t *testing.T) {
	tests := []struct {
		name     string
		flag     string
		project  string
		settings string
		want     string
		wantErr  error
	}{
		{name: "flag wins", flag: "cli:dev", project: "project:dev", settings: "global:dev", want: "cli:dev"},
		{name: "flag only", flag: "cli:dev", want: "cli:dev"},
		{name: "project wins over settings", project: "project:dev", settings: "global:dev", want: "project:dev"},
		{name: "project only", project: "project:dev", want: "project:dev"},
		{name: "settings only", settings: "global:dev", want: "global:dev"},
		{name: "all empty", wantErr: errNoImage},
		{name: "all blank", flag: "   ", project: "  ", settings: "  \t", wantErr: errNoImage},
		{name: "values are trimmed", project: " project:dev ", want: "project:dev"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveImage(tt.flag, tt.project, tt.settings)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}

			if got != tt.want {
				t.Errorf("image = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResolveImage_InvalidReference(t *testing.T) {
	for _, tc := range []struct{ name, flag, project, settings string }{
		{name: "flag with leading dash", flag: "--privileged", project: "project:dev", settings: "global:dev"},
		{name: "uppercase flag", flag: "MyImage:latest"},
		{name: "invalid project image", project: "Bad", settings: "global:dev"},
		{name: "invalid settings image", settings: "Bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveImage(tc.flag, tc.project, tc.settings)
			if err == nil || errors.Is(err, errNoImage) {
				t.Fatalf("err = %v, want invalid-reference error", err)
			}

			if !strings.Contains(err.Error(), "invalid image reference") {
				t.Errorf("err = %v, want it to mention the invalid reference", err)
			}

			if got != "" {
				t.Errorf("image = %q, want empty", got)
			}
		})
	}
}
