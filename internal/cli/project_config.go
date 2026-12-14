package cli

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/Zwergpro/makeslop/internal/projectconfig"
)

const configFlag = "config"

func bindConfigFlag(cmd *cobra.Command) {
	cmd.Flags().StringP(configFlag, "c", "", "project config file to use instead of .makeslop.yaml")
}

func selectedConfigPath(cmd *cobra.Command, pwd string) (string, error) {
	if !cmd.Flags().Changed(configFlag) {
		return "", nil
	}

	selected, err := cmd.Flags().GetString(configFlag)
	if err != nil {
		return "", err
	}

	if selected == "" {
		return "", errors.New("--config must not be empty")
	}

	// Keep parent components intact until symlinks are resolved, and leave the
	// final component untouched so LoadFile can reject symlinked files.
	if !filepath.IsAbs(selected) {
		selected = pwd + string(filepath.Separator) + selected
	}

	parent, filename := filepath.Split(selected)
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", fmt.Errorf("--config %q: resolve parent: %w", selected, err)
	}

	return filepath.Join(resolved, filename), nil
}

func loadMainConfig(root, path string) (projectconfig.Config, error) {
	if path == "" {
		return projectconfig.Load(root)
	}

	return projectconfig.LoadFile(root, path)
}

func alternateConfigPath(root, selected string) string {
	if selected == "" {
		return ""
	}

	if rel, err := filepath.Rel(root, selected); err == nil && filepath.IsLocal(rel) {
		return rel
	}

	return ""
}
