package projectconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/Zwergpro/makeslop/internal/config"
)

// Stub enables secret masking but leaves all persistent mounts opt-in.
var Stub = []byte(`exclude:
  scan:
    patterns:
      - "*.env"
      - ".env.*"
      - "*.pem"
      - "*.key"
      - "*.p12"
      - "*.pfx"
      - "*.tfstate"
      - "id_rsa*"
      - "id_ed25519*"
      - ".npmrc"
      - ".netrc"
      - ".git-credentials"
      - ".pypirc"
      - ".htpasswd"
      - "service-account*.json"
      - "kubeconfig"
      - "*.kubeconfig"
    skip-dirs:
      - .git
      - node_modules
      - vendor
      - .venv
  files: []
  dirs: []
cache:
  shared: []
  local: []
  static: []
  # shared: [.claude, .codex]  # shared storage -> container home
  # local: [docs]             # workspace storage -> container project
  # static: ["~/.claude.json:~/.claude.json"]  # existing file or directory
  # Append :ro for read-only or :rw for read-write (default) to any entry.
  # local: [docs:ro]
  # static: ["./tools:/opt/tools:ro"]
  # Relative container paths resolve from the main project's container root.
  # static: ["~/.makeslop/settings.json:./settings.json:ro"]
# join: ["../lib:ro", "../util"]
# Container networking (compose names; makeslop attaches, never creates):
# network_mode: "container:proxy"   # bridge | host | none | container:<name> | <network>
# networks: [myapp_default]         # alternative to network_mode; not both
`)

// Filename is the project-local config file name, relative to the project root.
const Filename = ".makeslop.yaml"

// ErrConfigSymlink is returned when Filename is a symlink rather than a
// regular file.
var ErrConfigSymlink = errors.New(Filename + " is a symlink — the project config must be a regular file")

// Excludes is the parsed, validated, host-resolved result of Load.
// Files/Dirs are absolute beneath root; DeclaredPaths retains relative declarations.
// Each list is deduplicated and sorted.
type Excludes struct {
	// DeclaredPaths retains relative declarations even when stat filtering drops them.
	DeclaredPaths []string
	Files         []string // absolute host paths; /dev/null overlay targets
	Dirs          []string // absolute host paths; tmpfs overlay targets
	Patterns      []string // basename globs for the WalkDir secret scan; deduped and sorted
	SkipDirs      []string // bare directory names pruned during the WalkDir scan; deduped and sorted
	Warnings      []string // human-readable notices about dropped entries (e.g. symlinks); callers should surface these
}

// Env is the parsed environments: block.
type Env struct {
	Static []string // "KEY=VALUE" in file order
	Host   []string // sorted, deduped variable names to copy from the host
}

// Network is the parsed container networking configuration. The zero value
// means Docker's default (bridge, no --network flag). At most one field is set.
type Network struct {
	Mode     string   // "" = Docker default; bridge|host|none|container:<x>|<network>
	Networks []string // file order kept; the first is the primary network
}

// yamlSchema is the strict decode target. KnownFields(true) rejects any unknown
// key.
type yamlSchema struct {
	Image   string `yaml:"image"`
	Exclude struct {
		Scan struct {
			Patterns []string `yaml:"patterns"`
			SkipDirs []string `yaml:"skip-dirs"`
		} `yaml:"scan"`
		Dirs  []string `yaml:"dirs"`
		Files []string `yaml:"files"`
	} `yaml:"exclude"`
	Cache yaml.Node `yaml:"cache"`
	// Decoded as a raw yaml.Node and walked by validateEnvironments: that gives
	// lenient scalar coercion (numbers/booleans become their string forms) and a
	// targeted error for KEY: value entries placed directly under environments:.
	Environments yaml.Node `yaml:"environments"`
	NetworkMode  string    `yaml:"network_mode"`
	// Decoded as a raw yaml.Node so compose's mapping form gets a targeted
	// error instead of a yaml type error (see decodeNetworks).
	Networks yaml.Node `yaml:"networks"`
	Join     []string  `yaml:"join"`
}

// Scaffold preserves existing regular configs. Symlinks are rejected because
// Load and the read-only self-bind require a real file. root must be resolved.
func Scaffold(root string) error {
	path := filepath.Join(root, Filename)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			// EEXIST could mean a regular file (idempotent success) or a symlink
			// (which O_EXCL treats as existing). Lstat to distinguish.
			info, lstErr := os.Lstat(path)
			if lstErr != nil {
				return fmt.Errorf("scaffold %s: %w", Filename, lstErr)
			}
			if info.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("projectconfig: %w", ErrConfigSymlink)
			}
			return nil
		}
		return fmt.Errorf("scaffold %s: %w", Filename, err)
	}
	defer f.Close()
	if _, err := f.Write(Stub); err != nil {
		// Remove the partial file so a retry isn't blocked by O_EXCL seeing
		// ErrExist and returning nil, leaving the file corrupt forever.
		writeErr := fmt.Errorf("scaffold %s: %w", Filename, err)
		if removeErr := os.Remove(path); removeErr != nil {
			return fmt.Errorf("%w; also failed to remove partial file (manual cleanup required): %v", writeErr, removeErr)
		}
		return writeErr
	}
	return nil
}

// Config is the parsed, validated project configuration.
type Config struct {
	// Image is the normalized project image, or empty when unset.
	Image string

	// Excludes holds file/dir masks and scan patterns. Excludes.Warnings
	// carries human-readable notices for symlinked entries (dropped with a
	// warning); missing entries and non-symlink wrong-type drops stay silent.
	Excludes Excludes
	// Cache contains only explicitly configured mounts; its zero value mounts nothing.
	Cache CacheMounts
	// Env holds static "KEY=VALUE" pairs and host variable names from
	// environments:; zero Env{} when the block is absent. Load never reads the
	// process environment: callers resolve Env.Host themselves.
	Env Env
	// Network holds network_mode / networks; zero Network{} (Docker default)
	// when both are absent or empty.
	Network Network

	// Join holds raw join arguments in file order; callers resolve the paths.
	Join []string
}

// defaultConfig is returned when .makeslop.yaml is absent or empty.
func defaultConfig() Config {
	return Config{}
}

// Load parses the project config. It rejects symlinks because following one can
// bypass masking or the read-only bind. root must be absolute and resolved.
func Load(root string) (Config, error) {
	return load(root, "", false)
}

// LoadExisting requires the config so removal after validation cannot disable masking.
func LoadExisting(root string) (Config, error) {
	return load(root, "", true)
}

// LoadFile requires the selected regular file. It opens path as given and
// resolves project-relative declarations against root, not the file's directory.
// As with Load, root must be absolute and resolved.
func LoadFile(root, path string) (Config, error) {
	if path == "" {
		return Config{}, errors.New("projectconfig: config path must not be empty")
	}

	return load(root, path, true)
}

// An empty path selects the default file and retains its diagnostics.
func load(root, path string, required bool) (Config, error) {
	isDefault := path == ""
	displayPath := path

	if isDefault {
		path = filepath.Join(root, Filename)
		displayPath = Filename
	}

	readError := func(err error) error {
		if isDefault {
			return fmt.Errorf("projectconfig: read %s: %w", Filename, err)
		}

		// The filesystem error already includes the selected path.
		return fmt.Errorf("projectconfig: %w", err)
	}

	// Check the type before reading so links cannot bypass masking and other
	// nonregular files (e.g. named pipes) aren't opened.
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !required {
			return defaultConfig(), nil
		}

		return Config{}, readError(err)
	}

	if info.Mode()&fs.ModeSymlink != 0 {
		if isDefault {
			return Config{}, fmt.Errorf("projectconfig: %w", ErrConfigSymlink)
		}

		return Config{}, fmt.Errorf("projectconfig: %s is a symlink; expected a regular file", path)
	}

	if !info.Mode().IsRegular() {
		return Config{}, fmt.Errorf("projectconfig: read %s: the project config must be a regular file", displayPath)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, readError(err)
	}

	// Strict mode: unknown fields error out, surfacing typos.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var schema yamlSchema

	if err := dec.Decode(&schema); err != nil {
		if errors.Is(err, io.EOF) {
			// Empty, whitespace-only, or comment-only YAML: zero config.
			return defaultConfig(), nil
		}

		return Config{}, fmt.Errorf("projectconfig: parse %s: %w", displayPath, err)
	}

	cfg, err := validateSchema(root, &schema)
	if err != nil && !isDefault {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}

	return cfg, err
}

func validateSchema(root string, schema *yamlSchema) (Config, error) {
	image, err := config.NormalizeImage(schema.Image)
	if err != nil {
		return Config{}, fmt.Errorf("projectconfig: image: %w", err)
	}

	patterns, err := validatePatterns(schema.Exclude.Scan.Patterns)
	if err != nil {
		return Config{}, err
	}
	skipDirs, err := validateSkipDirs(schema.Exclude.Scan.SkipDirs)
	if err != nil {
		return Config{}, err
	}

	cleanedFiles, err := validateEntries(schema.Exclude.Files, "exclude.files")
	if err != nil {
		return Config{}, err
	}
	cleanedDirs, err := validateEntries(schema.Exclude.Dirs, "exclude.dirs")
	if err != nil {
		return Config{}, err
	}

	// A path in both lists is an error. Checked before stat-drop so the error is
	// deterministic regardless of on-disk state.
	seen := make(map[string]struct{}, len(cleanedFiles))
	for _, rel := range cleanedFiles {
		seen[rel] = struct{}{}
	}
	for _, rel := range cleanedDirs {
		if _, ok := seen[rel]; ok {
			return Config{}, fmt.Errorf("projectconfig: path %q listed in both exclude.files and exclude.dirs", rel)
		}
	}

	files, fileWarnings, err := statFilter(root, cleanedFiles, func(info os.FileInfo) bool { return info.Mode().IsRegular() })
	if err != nil {
		return Config{}, err
	}
	dirs, dirWarnings, err := statFilter(root, cleanedDirs, func(info os.FileInfo) bool { return info.IsDir() })
	if err != nil {
		return Config{}, err
	}

	files = dedupSorted(files)
	dirs = dedupSorted(dirs)

	// Merge warnings from both lists; deduplicate and sort.
	warnings := dedupSorted(append(fileWarnings, dirWarnings...))

	cacheCfg, err := decodeCache(&schema.Cache)
	if err != nil {
		return Config{}, err
	}

	env, err := validateEnvironments(&schema.Environments)
	if err != nil {
		return Config{}, err
	}

	nets, err := decodeNetworks(&schema.Networks)
	if err != nil {
		return Config{}, err
	}
	netCfg, err := validateNetwork(schema.NetworkMode, nets)
	if err != nil {
		return Config{}, err
	}

	return Config{
		Image: image,
		Excludes: Excludes{
			Files: files, Dirs: dirs, Patterns: patterns, SkipDirs: skipDirs, Warnings: warnings,
			DeclaredPaths: dedupSorted(append(cleanedFiles, cleanedDirs...)),
		},
		Cache:   cacheCfg,
		Env:     env,
		Network: netCfg,
		Join:    schema.Join,
	}, nil
}

// networkNameRe is a permissive network/container name check (Docker's own
// container-name pattern also requires at least two characters; anything this
// accepts that Docker does not is reported as not found by the preflight).
// Container IDs (hex) match too.
var networkNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// containerPrefix marks a network_mode that joins another container's
// network namespace.
const containerPrefix = "container:"

// builtinModes are daemon built-in network modes with no network object to
// inspect; "default" is a bridge alias. None of them may appear in networks.
var builtinModes = map[string]struct{}{
	"bridge":  {},
	"host":    {},
	"none":    {},
	"default": {},
}

// isBuiltinMode reports whether mode is one of builtinModes.
func isBuiltinMode(mode string) bool {
	_, ok := builtinModes[mode]
	return ok
}

// ContainerTarget returns the container name of a container:<name> mode.
func (n Network) ContainerTarget() (string, bool) {
	return strings.CutPrefix(n.Mode, containerPrefix)
}

// NeedsInspect reports whether n references a container or network the daemon
// must be asked about (false for unset and built-in modes).
func (n Network) NeedsInspect() bool {
	if len(n.Networks) > 0 {
		return true
	}
	return n.Mode != "" && !isBuiltinMode(n.Mode)
}

// decodeNetworks turns the networks: node into raw entries. An absent or null
// node yields nil and an empty list an empty slice; validateNetwork treats both
// as unset. The compose mapping form gets a targeted error; entries must be
// non-null, non-empty scalars.
func decodeNetworks(node *yaml.Node) ([]string, error) {
	n := deref(node)
	if n.Kind == 0 || isNull(n) {
		return nil, nil
	}
	switch n.Kind {
	case yaml.SequenceNode:
	case yaml.MappingNode:
		return nil, errors.New("projectconfig: networks must be a list of names; per-network options are not supported")
	default:
		return nil, errors.New("projectconfig: networks must be a list of names")
	}
	out := make([]string, 0, len(n.Content))
	for _, e := range n.Content {
		e = deref(e)
		if e.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("projectconfig: networks entry at line %d must be a network name", e.Line)
		}
		if isNull(e) || e.Value == "" {
			return nil, fmt.Errorf("projectconfig: empty entry in networks at line %d", e.Line)
		}
		out = append(out, e.Value)
	}
	return out, nil
}

// validateNetwork validates network_mode / networks into a Network. An empty
// mode and an empty networks list both mean unset; setting both is an error.
// No mode list is hard-coded: any name-shaped mode is passed to the daemon,
// which decides. Built-in modes (bridge/host/none/default) and container:
// are rejected in networks: the docker CLI refuses to mix them with
// user-defined networks. Messages quote the offending name (network and
// container names are not secret).
func validateNetwork(mode string, nets []string) (Network, error) {
	if mode != "" && len(nets) > 0 {
		return Network{}, errors.New("projectconfig: set either network_mode or networks, not both")
	}
	if mode != "" {
		if target, ok := strings.CutPrefix(mode, containerPrefix); ok {
			if target == "" {
				return Network{}, fmt.Errorf("projectconfig: network_mode %q has no container name", mode)
			}
			if !networkNameRe.MatchString(target) {
				return Network{}, fmt.Errorf("projectconfig: network_mode %q: invalid container name %q", mode, target)
			}
		} else if !networkNameRe.MatchString(mode) {
			return Network{}, fmt.Errorf("projectconfig: invalid network_mode %q", mode)
		}
		return Network{Mode: mode}, nil
	}
	if len(nets) == 0 {
		return Network{}, nil
	}
	seen := make(map[string]struct{}, len(nets))
	for _, name := range nets {
		switch {
		case isBuiltinMode(name), strings.HasPrefix(name, containerPrefix):
			return Network{}, fmt.Errorf("projectconfig: networks entry %q is a network_mode, not a network", name)
		case !networkNameRe.MatchString(name):
			return Network{}, fmt.Errorf("projectconfig: invalid network name %q in networks", name)
		}
		if _, dup := seen[name]; dup {
			return Network{}, fmt.Errorf("projectconfig: duplicate network %q in networks", name)
		}
		seen[name] = struct{}{}
	}
	return Network{Networks: nets}, nil
}

// validateEntries cleans and validates relative paths, erroring on the first
// invalid entry.
func validateEntries(entries []string, listName string) ([]string, error) {
	cleaned := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry == "" {
			return nil, fmt.Errorf("projectconfig: empty path in %s", listName)
		}
		if filepath.IsAbs(entry) {
			return nil, fmt.Errorf("projectconfig: absolute path %q in %s; must be relative to project root", entry, listName)
		}
		c := filepath.Clean(entry)
		if !filepath.IsLocal(c) {
			return nil, fmt.Errorf("projectconfig: path %q escapes project root", entry)
		}
		// "foo/.." cleans to "." — a tmpfs or /dev/null overlay on "." would shadow the workspace root.
		if c == "." {
			return nil, fmt.Errorf("projectconfig: path %q refers to project root; entries must be strictly under root", entry)
		}
		if c == Filename || strings.HasPrefix(c, Filename+"/") {
			return nil, fmt.Errorf("projectconfig: path %q collides with a reserved policy path", c)
		}
		cleaned = append(cleaned, c)
	}
	return cleaned, nil
}

// validatePatterns rejects path globs because Scan matches basenames only;
// accepting them would silently leave files unmasked.
func validatePatterns(entries []string) ([]string, error) {
	for _, p := range entries {
		if p == "" {
			return nil, fmt.Errorf("projectconfig: empty pattern in exclude.scan.patterns")
		}
		// A path glob cannot match a basename.
		if strings.Contains(p, "/") {
			return nil, fmt.Errorf("projectconfig: scan pattern %q contains a path separator — patterns match basenames only", p)
		}
		// Matching against "" validates glob syntax without matching anything.
		if _, err := filepath.Match(p, ""); err != nil {
			return nil, fmt.Errorf("projectconfig: invalid scan pattern %q: %w", p, err)
		}
	}
	// No filepath.Clean: these are basename globs, not paths — cleaning would
	// mangle entries like ".env.*".
	return dedupSorted(entries), nil
}

// validateSkipDirs validates exclude.scan.skip-dirs bare directory names,
// rejecting empty entries, path separators, and "."/"..". Returns deduplicated,
// sorted names.
func validateSkipDirs(entries []string) ([]string, error) {
	for _, d := range entries {
		if d == "" {
			return nil, fmt.Errorf("projectconfig: empty entry in exclude.scan.skip-dirs")
		}
		if d == "." || d == ".." {
			return nil, fmt.Errorf("projectconfig: skip-dir %q must be a bare directory name", d)
		}
		if strings.Contains(d, "/") {
			return nil, fmt.Errorf("projectconfig: skip-dir %q must be a bare directory name", d)
		}
	}
	return dedupSorted(entries), nil
}

// validateEnvironments parses static pairs and host names from raw YAML nodes.
// Raw nodes need explicit duplicate-key and alias checks. Errors include names
// or line numbers, never values, which may contain secrets.
func validateEnvironments(node *yaml.Node) (Env, error) {
	n := deref(node)
	if n.Kind == 0 || isNull(n) {
		return Env{}, nil
	}
	if n.Kind != yaml.MappingNode {
		return Env{}, errors.New(`projectconfig: environments must be a mapping with optional "static" and "host" keys`)
	}

	var staticNode, hostNode *yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := deref(n.Content[i]), deref(n.Content[i+1])
		if k.Kind != yaml.ScalarNode || isNull(k) {
			return Env{}, fmt.Errorf("projectconfig: environments: key at line %d must be a non-null scalar", k.Line)
		}
		if isMerge(k) {
			return Env{}, errors.New("projectconfig: environments: merge keys (<<) are not supported")
		}
		switch k.Value {
		case "static":
			if staticNode != nil {
				return Env{}, errors.New(`projectconfig: duplicate key "static" in environments`)
			}
			staticNode = v
		case "host":
			if hostNode != nil {
				return Env{}, errors.New(`projectconfig: duplicate key "host" in environments`)
			}
			hostNode = v
		default:
			if v.Kind == yaml.ScalarNode && !isSubKeyTypo(k.Value) {
				return Env{}, errors.New(`projectconfig: environments: variables must be listed under environments.static, not directly under environments`)
			}
			return Env{}, fmt.Errorf("projectconfig: unknown key %q in environments (allowed: static, host)", k.Value)
		}
	}

	static, err := validateStaticEnv(staticNode)
	if err != nil {
		return Env{}, err
	}
	host, err := validateHostEnv(hostNode)
	if err != nil {
		return Env{}, err
	}
	hostSet := make(map[string]struct{}, len(host))
	for _, name := range host {
		hostSet[name] = struct{}{}
	}
	for _, pair := range static {
		key, _, _ := strings.Cut(pair, "=")
		if _, ok := hostSet[key]; ok {
			return Env{}, fmt.Errorf("projectconfig: environment key %q listed in both environments.static and environments.host", key)
		}
	}
	return Env{Static: static, Host: host}, nil
}

// flatFormHint is appended to static:/host: shape errors when the value is a
// scalar: that is what a variable named "static" or "host" placed directly
// under environments: looks like.
const flatFormHint = " (variables belong under environments.static)"

// shapeErr returns a static:/host: shape error, with flatFormHint appended
// when node is a scalar.
func shapeErr(node *yaml.Node, msg string) error {
	if node.Kind == yaml.ScalarNode {
		msg += flatFormHint
	}
	return errors.New(msg)
}

// validateStaticEnv keeps file order; run sorts pairs after host lookup.
func validateStaticEnv(node *yaml.Node) ([]string, error) {
	if node == nil || isNull(node) {
		return nil, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, shapeErr(node, "projectconfig: environments.static must be a mapping of KEY: value")
	}
	keys := make(map[string]struct{}, len(node.Content)/2)
	var result []string
	for i := 0; i+1 < len(node.Content); i += 2 {
		kn, v := deref(node.Content[i]), deref(node.Content[i+1])
		if kn.Kind != yaml.ScalarNode || isNull(kn) {
			return nil, fmt.Errorf("projectconfig: environments.static: key at line %d must be a non-null scalar", kn.Line)
		}
		if isMerge(kn) {
			return nil, errors.New("projectconfig: environments.static: merge keys (<<) are not supported")
		}
		k := kn.Value
		if k == "" {
			return nil, errors.New("projectconfig: empty key in environments.static")
		}
		// Line number, not the key: a malformed key may be a pasted KEY=secret.
		if strings.Contains(k, "=") {
			return nil, fmt.Errorf("projectconfig: environments.static: key at line %d must not contain '='", kn.Line)
		}
		if strings.ContainsAny(k, "\n\r\t") {
			return nil, fmt.Errorf("projectconfig: environments.static: key at line %d must not contain newline, carriage-return, or tab characters", kn.Line)
		}
		if _, dup := keys[k]; dup {
			return nil, fmt.Errorf("projectconfig: duplicate key %q in environments.static", k)
		}
		keys[k] = struct{}{}
		if v.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("projectconfig: environments.static: key %q must be a scalar value", k)
		}
		if isNull(v) {
			return nil, fmt.Errorf("projectconfig: environments.static: key %q has no value", k)
		}
		if strings.ContainsAny(v.Value, "\n\r\t") {
			return nil, fmt.Errorf("projectconfig: environments.static: key %q value must not contain newline, carriage-return, or tab characters", k)
		}
		result = append(result, k+"="+v.Value)
	}
	return result, nil
}

// validateHostEnv rejects whitespace and cites lines rather than entries:
// a malformed entry may contain a pasted NAME=secret.
func validateHostEnv(node *yaml.Node) ([]string, error) {
	if node == nil || isNull(node) {
		return nil, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, shapeErr(node, "projectconfig: environments.host must be a list of variable names")
	}
	var names []string
	for _, e := range node.Content {
		e = deref(e)
		if e.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("projectconfig: environments.host entry at line %d must be a variable name", e.Line)
		}
		if isNull(e) || e.Value == "" {
			return nil, fmt.Errorf("projectconfig: environments.host entry at line %d has no name", e.Line)
		}
		if strings.Contains(e.Value, "=") {
			return nil, fmt.Errorf("projectconfig: environments.host entry at line %d must not contain '='", e.Line)
		}
		if strings.IndexFunc(e.Value, unicode.IsSpace) >= 0 {
			return nil, fmt.Errorf("projectconfig: environments.host entry at line %d must not contain whitespace", e.Line)
		}
		names = append(names, e.Value)
	}
	return dedupSorted(names), nil
}

// isSubKeyTypo reports whether an unknown environments: key is a misspelled
// static/host (other case, or a trailing "s") rather than a variable placed
// directly under environments:. All-uppercase keys are taken as variable names (HOST: db.local).
func isSubKeyTypo(k string) bool {
	if k == strings.ToUpper(k) {
		return false
	}
	switch strings.TrimSuffix(strings.ToLower(k), "s") {
	case "static", "host":
		return true
	}
	return false
}

// deref resolves aliases because decoding into yaml.Node leaves them intact.
func deref(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

// isMerge reports whether n is a YAML merge key (<<).
func isMerge(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!merge"
}

// isNull reports whether n is a null scalar (bare "KEY:", "~", or "null").
func isNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null"
}

// statFilter warns on symlinks because silently skipping one may expose its
// target. Missing paths and wrong non-symlink types are ignored.
func statFilter(root string, cleaned []string, keep func(os.FileInfo) bool) (result, warnings []string, err error) {
	for _, rel := range cleaned {
		abs := filepath.Join(root, rel)
		info, statErr := os.Lstat(abs)
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			return nil, nil, fmt.Errorf("projectconfig: stat %s: %w", rel, statErr)
		}
		// Masking a link is ambiguous; warn rather than imply its target is safe.
		if info.Mode()&os.ModeSymlink != 0 {
			warnings = append(warnings, fmt.Sprintf("path %q is a symlink and is NOT masked", rel))
			continue
		}
		if !keep(info) {
			continue // non-symlink wrong-type drop (e.g. dir listed in files): stay silent
		}
		result = append(result, abs)
	}
	return result, warnings, nil
}

// dedupSorted returns a deduplicated, sorted copy; input is not modified.
func dedupSorted(paths []string) []string {
	if len(paths) == 0 {
		return paths
	}
	cp := make([]string, len(paths))
	copy(cp, paths)
	sort.Strings(cp)
	// Aliasing cp[:1] as output is safe: dedup only shrinks, so out never
	// overtakes the read head and never clobbers unprocessed elements.
	out := cp[:1]
	for _, p := range cp[1:] {
		if p != out[len(out)-1] {
			out = append(out, p)
		}
	}
	return out
}
