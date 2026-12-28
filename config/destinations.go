package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
)

// destSchema declares the parameter schema for one destination type, which
// drives validation: required and optional fields, and secret handling.
type destSchema struct {
	// requiredString fields must be present as plain strings and non-empty.
	requiredString []string
	// optionalString fields are passed through if set; absent is fine.
	optionalString []string
	// secretFields accept either a string literal or an inline table
	// { env = "VAR" }.
	secretFields []string
	// requiredSecret fields accept the same forms as secretFields but
	// must resolve to a non-empty value.
	requiredSecret []string
}

// destSchemas registers every supported destination type. Adding a new type
// here is the only place that needs to change for the config to accept it;
// validateAndResolveParams walks the schema.
var destSchemas = map[string]destSchema{
	// A local destination takes the universal keys alone; root is its path.
	"local": {},
	"sftp": {
		// known_hosts_file holds the server's host key, ~/.ssh/known_hosts
		// when unset. host_key_algorithms is a space-separated list pinning
		// the accepted host-key algorithms.
		requiredString: []string{"host", "user"},
		optionalString: []string{"port", "key_file", "known_hosts_file", "host_key_algorithms"},
		secretFields:   []string{"password"},
	},
	"kopia": {
		// root is the local filesystem path of the kopia repository.
		// The password unlocks the repository (and creates it on first
		// use); kopia encrypts the repository contents itself.
		// verify_files_percent is the percentage of each new snapshot's files
		// `kopia snapshot verify` reads back, and with that whether the sync
		// counts as verified (default applied by the kopia handler when
		// unset).
		optionalString: []string{"verify_files_percent"},
		requiredSecret: []string{"password"},
	},
}

// cloudTypes are the object-storage types, refused until squirrel has a
// transport of its own for them.
var cloudTypes = map[string]bool{"s3": true, "b2": true, "gcs": true}

// SupportedTypes returns the sorted list of destination types squirrel
// supports. Used by error messages so users see what they could have
// typed.
func SupportedTypes() []string {
	out := make([]string, 0, len(destSchemas))
	for t := range destSchemas {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

func resolveDestination(name string, raw map[string]any) (*Destination, error) {
	if !nameRE.MatchString(name) {
		return nil, fmt.Errorf("invalid destination name (must match %s)", nameRE)
	}
	if err := refuseCrypt(raw); err != nil {
		return nil, err
	}
	typ, schema, err := resolveDestinationType(raw)
	if err != nil {
		return nil, err
	}
	root, err := resolveRoot(raw)
	if err != nil {
		return nil, err
	}
	if typ != "sftp" && (root == "~" || strings.HasPrefix(root, "~/")) {
		if root, err = expandPath(root); err != nil {
			return nil, err
		}
	}
	layout, err := resolveLayout(raw, typ)
	if err != nil {
		return nil, err
	}
	encrypted, err := resolveEncrypted(raw, typ, layout)
	if err != nil {
		return nil, err
	}
	hashAlgo, err := resolveHashAlgo(raw, typ, layout)
	if err != nil {
		return nil, err
	}
	concurrency, err := resolveConcurrency(raw, typ)
	if err != nil {
		return nil, err
	}
	pack, err := resolvePackKnobs(raw, layout)
	if err != nil {
		return nil, err
	}
	verifyEvery, err := resolveVerifyDuration(raw, "verify_every", typ)
	if err != nil {
		return nil, err
	}
	verifyWarnAfter, err := resolveVerifyDuration(raw, "verify_warn_after", typ)
	if err != nil {
		return nil, err
	}
	params, err := validateAndResolveParams(schema, raw)
	if err != nil {
		return nil, err
	}
	return &Destination{
		Name: name, Type: typ, Root: root, Layout: layout, Params: params,
		HashAlgo: hashAlgo, Concurrency: concurrency, Encrypted: encrypted,
		PackThreshold: pack.threshold, PackSize: pack.size, ZstdLevel: pack.zstdLevel,
		VerifyEvery: verifyEvery, VerifyWarnAfter: verifyWarnAfter,
	}, nil
}

// How an error over a setting of an older version ends. A new config can raise
// those that end with olderConfigAdvice too.
const (
	seeUpgradingGuide = " — see the upgrading guide"
	olderConfigAdvice = " — for a config from an older version, see the upgrading guide"
)

// refuseCrypt stops at a `crypt` block before any other check can ask for an
// edit: the block may hold the only copy of the passwords that open the files
// stored with it.
func refuseCrypt(raw map[string]any) error {
	if _, ok := raw["crypt"]; !ok {
		return nil
	}
	return errors.New("crypt is refused: this encryption no longer exists in squirrel. Before you remove the block, save its passwords, and the values of any environment variables it names, somewhere safe: the files stored with it open only with them. `encrypted = false` would store new files readable to whoever can read the destination" + seeUpgradingGuide)
}

// resolveDestinationType reads the required `type` key and the schema it
// selects.
func resolveDestinationType(raw map[string]any) (string, destSchema, error) {
	typ, ok := raw["type"].(string)
	if !ok || typ == "" {
		return "", destSchema{}, errors.New("type is required")
	}
	if cloudTypes[typ] {
		return "", destSchema{}, fmt.Errorf("type %q waits for squirrel's own cloud transport, which is not built yet (supported: %v)%s", typ, SupportedTypes(), olderConfigAdvice)
	}
	schema, ok := destSchemas[typ]
	if !ok {
		return "", destSchema{}, fmt.Errorf("unsupported destination type %q (supported: %v)", typ, SupportedTypes())
	}
	return typ, schema, nil
}

// resolveRoot reads the required, non-empty `root` key.
func resolveRoot(raw map[string]any) (string, error) {
	rootAny, ok := raw["root"]
	if !ok {
		return "", errors.New("root is required")
	}
	root, ok := rootAny.(string)
	if !ok || root == "" {
		return "", errors.New("root must be a non-empty string")
	}
	return root, nil
}

// resolveEncrypted reads the `encrypted` key, which an sftp destination has
// to state. Only the packed layout can be encrypted.
func resolveEncrypted(raw map[string]any, typ, layout string) (bool, error) {
	v, ok := raw["encrypted"]
	switch {
	case !ok && typ == "sftp":
		return false, errors.New("encrypted is required on an sftp destination: `encrypted = true` encrypts every file and needs layout = \"packed\", `encrypted = false` leaves the files readable to whoever can read the server" + olderConfigAdvice)
	case !ok:
		return false, nil
	case typ == "kopia":
		return false, errors.New(`encrypted does not apply to type "kopia", whose repositories kopia encrypts itself`)
	}
	switch encrypted, isBool := v.(bool); {
	case !isBool:
		return false, errors.New("encrypted must be true or false")
	case encrypted && layout != LayoutPacked:
		return false, fmt.Errorf("encrypted = true needs layout = \"packed\": the %q layout cannot be encrypted", layout)
	default:
		return encrypted, nil
	}
}

// resolveVerifyDuration validates the optional per-destination `verify_every`
// or `verify_warn_after`. Both concern `squirrel verify`, which is meaningful
// only where squirrel records what it stored, which a kopia repository is not.
// Empty stays zero: the [agent] value and the default may still apply.
func resolveVerifyDuration(raw map[string]any, key, typ string) (time.Duration, error) {
	v, err := optionalString(raw, key)
	if err != nil {
		return 0, err
	}
	if v != "" && typ == "kopia" {
		return 0, fmt.Errorf(`%s does not apply to type "kopia": squirrel keeps no records of what kopia stored to re-check`, key)
	}
	return parseVolumeCadence(key, v)
}

// sftpHashAlgos are the valid values for `hash_algo`: the hashes whose
// server command (md5sum, sha1sum, sha256sum, b3sum) squirrel runs, and
// which it computes itself to check the server's answer.
var sftpHashAlgos = map[string]bool{"md5": true, "sha1": true, "sha256": true, "blake3": true}

// resolveHashAlgo validates the optional `hash_algo` key: which hash
// command the sftp server runs to fingerprint what squirrel stored. A packed
// sftp destination defaults to "sha256". Every other shape runs no command,
// so the key is rejected there.
func resolveHashAlgo(raw map[string]any, typ, layout string) (string, error) {
	v, err := optionalString(raw, "hash_algo")
	if err != nil {
		return "", err
	}
	switch {
	case v == "" && typ == "sftp" && layout == LayoutPacked:
		return "sha256", nil
	case v == "":
		return "", nil
	case typ != "sftp":
		return "", fmt.Errorf(`hash_algo is only supported on type "sftp" destinations, not %q`, typ)
	case layout != LayoutPacked:
		return "", errors.New("hash_algo names the hash command run on the sftp server, and a mirror runs none: squirrel hashes every file as it sends it" + olderConfigAdvice)
	case !sftpHashAlgos[v]:
		return "", fmt.Errorf("unknown hash_algo %q (supported: %v)", v, sortedKeys(sftpHashAlgos))
	}
	return v, nil
}

// resolveConcurrency validates the optional `concurrency` key: a positive
// integer, how many files a push writes at once. Kopia drives its own
// parallelism, so the key is rejected there.
func resolveConcurrency(raw map[string]any, typ string) (int, error) {
	v, ok := raw["concurrency"]
	if !ok {
		return 0, nil
	}
	if typ == "kopia" {
		return 0, errors.New("concurrency sets how many files squirrel writes at once, and a kopia destination is written by kopia")
	}
	n, isInt := v.(int64)
	if !isInt || n <= 0 {
		return 0, errors.New("concurrency must be a positive integer")
	}
	return int(n), nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// resolveLayout validates the optional `layout` key of a destination. An
// absent key resolves to LayoutMirror. LayoutPacked is squirrel's own format,
// on any type but "kopia", whose repositories have their own.
func resolveLayout(raw map[string]any, typ string) (string, error) {
	v, err := optionalString(raw, "layout")
	if err != nil {
		return "", err
	}
	switch v {
	case "", LayoutMirror:
		return LayoutMirror, nil
	case LayoutPacked:
		if typ == "kopia" {
			return "", fmt.Errorf(`layout %q does not apply to type "kopia": kopia repositories have kopia's own format`, v)
		}
		return v, nil
	case "content-addressed":
		return "", fmt.Errorf("unknown layout %q (supported: %q, %q)%s", v, LayoutMirror, LayoutPacked, seeUpgradingGuide)
	default:
		return "", fmt.Errorf("unknown layout %q (supported: %q, %q)", v, LayoutMirror, LayoutPacked)
	}
}

// Pack-layout knob defaults, applied when a LayoutPacked destination omits
// the corresponding key. Sizes are in bytes.
const (
	defaultPackThreshold = 32 << 20  // 32 MiB
	defaultPackSize      = 128 << 20 // 128 MiB
	defaultZstdLevel     = 3
	// minZstdLevel/maxZstdLevel bound zstd_level to the range
	// klauspost/compress exposes: 1 (fastest) .. 4 (best).
	minZstdLevel = 1
	maxZstdLevel = 4
)

// packKnobs carries the resolved pack-layout tuning for one destination.
type packKnobs struct {
	threshold int64
	size      int64
	zstdLevel int
}

// resolvePackKnobs validates the optional pack_threshold, pack_size, and
// zstd_level keys. They tune only the packed layout, so on any other layout
// a present key is an error; LayoutPacked destinations get the defaults when a key is
// absent. Sizes are human strings like "32MiB"; zstd_level is an integer in
// [minZstdLevel, maxZstdLevel].
func resolvePackKnobs(raw map[string]any, layout string) (packKnobs, error) {
	if layout != LayoutPacked {
		for _, k := range []string{"pack_threshold", "pack_size", "zstd_level"} {
			if _, ok := raw[k]; ok {
				return packKnobs{}, fmt.Errorf("%s requires the %q layout", k, LayoutPacked)
			}
		}
		return packKnobs{}, nil
	}
	threshold, err := optionalSize(raw, "pack_threshold", defaultPackThreshold)
	if err != nil {
		return packKnobs{}, err
	}
	size, err := optionalSize(raw, "pack_size", defaultPackSize)
	if err != nil {
		return packKnobs{}, err
	}
	level, err := optionalZstdLevel(raw, "zstd_level", defaultZstdLevel)
	if err != nil {
		return packKnobs{}, err
	}
	return packKnobs{threshold: threshold, size: size, zstdLevel: level}, nil
}

// optionalSize parses a human size string (e.g. "32MiB") at key, returning
// def when the key is absent. The parsed value must be positive; zero or a
// negative/unparseable size is an error.
func optionalSize(raw map[string]any, key string, def int64) (int64, error) {
	v, ok := raw[key]
	if !ok {
		return def, nil
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return 0, fmt.Errorf(`%s must be a size string like "32MiB"`, key)
	}
	n, err := humanize.ParseBytes(s)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid size %q: %w", key, s, err)
	}
	if n == 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	if n > math.MaxInt64 {
		return 0, fmt.Errorf("%s: size %q is too large", key, s)
	}
	return int64(n), nil
}

// optionalZstdLevel parses the integer zstd_level at key, returning def when
// the key is absent. The value must fall within [minZstdLevel, maxZstdLevel].
func optionalZstdLevel(raw map[string]any, key string, def int) (int, error) {
	v, ok := raw[key]
	if !ok {
		return def, nil
	}
	n, ok := v.(int64)
	if !ok {
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	if n < minZstdLevel || n > maxZstdLevel {
		return 0, fmt.Errorf("%s must be between %d and %d (klauspost zstd fastest..best), got %d", key, minZstdLevel, maxZstdLevel, n)
	}
	return int(n), nil
}

// universalDestKeys are the destination keys every type accepts, resolved
// outside the per-type destSchema: squirrel's own concepts (type, root,
// encrypted, layout) and the layout knobs, each validated by its own resolver
// above. They are part of the destination config surface exactly like the
// schema fields, so they live at package level rather than inline in the
// unknown-field check that consumes them.
var universalDestKeys = []string{
	"type", "root", "encrypted", "layout",
	"hash_algo", "concurrency",
	"pack_threshold", "pack_size", "zstd_level",
	"verify_every", "verify_warn_after",
}

// validateAndResolveParams walks the schema, pulling each declared field
// out of raw and (for secrets) resolving { env = "..." } references. After
// the walk, any keys still in raw beyond {universal, schema-known} are
// unknown fields and surface as an error — strictness keeps typos from
// silently disabling a field.
func validateAndResolveParams(schema destSchema, raw map[string]any) (map[string]string, error) {
	out := make(map[string]string)
	seen := make(map[string]bool, len(universalDestKeys))
	for _, key := range universalDestKeys {
		seen[key] = true
	}
	for _, key := range schema.requiredString {
		v, err := requireString(raw, key)
		if err != nil {
			return nil, err
		}
		out[key] = v
		seen[key] = true
	}
	for _, key := range schema.optionalString {
		v, err := optionalString(raw, key)
		if err != nil {
			return nil, err
		}
		if v != "" {
			out[key] = v
		}
		seen[key] = true
	}
	for _, key := range schema.secretFields {
		v, err := resolveSecret(raw, key)
		if err != nil {
			return nil, err
		}
		if v != "" {
			out[key] = v
		}
		seen[key] = true
	}
	for _, key := range schema.requiredSecret {
		v, err := resolveSecret(raw, key)
		if err != nil {
			return nil, err
		}
		if v == "" {
			return nil, fmt.Errorf("%s is required", key)
		}
		out[key] = v
		seen[key] = true
	}
	for k := range raw {
		if !seen[k] {
			return nil, fmt.Errorf("unknown field %q", k)
		}
	}
	return out, nil
}

func requireString(raw map[string]any, key string) (string, error) {
	v, ok := raw[key]
	if !ok {
		return "", fmt.Errorf("%s is required", key)
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return "", fmt.Errorf("%s must be a non-empty string", key)
	}
	return s, nil
}

func optionalString(raw map[string]any, key string) (string, error) {
	v, ok := raw[key]
	if !ok {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return s, nil
}

// resolveSecret accepts either a plain string or an inline table of the
// form { env = "VAR_NAME" } and returns the resolved literal. An env
// reference whose variable is unset is a load-time error — we'd rather fail
// at load than with a more confusing message about a missing credential.
func resolveSecret(raw map[string]any, key string) (string, error) {
	v, ok := raw[key]
	if !ok {
		return "", nil
	}
	switch t := v.(type) {
	case string:
		return t, nil
	case map[string]any:
		env, ok := t["env"].(string)
		if !ok || env == "" {
			return "", fmt.Errorf("%s: inline table must have non-empty `env` key", key)
		}
		for k := range t {
			if k != "env" {
				return "", fmt.Errorf("%s: unknown inline key %q (only `env` is supported)", key, k)
			}
		}
		val := os.Getenv(env)
		if val == "" {
			return "", fmt.Errorf("%s: environment variable %s is not set", key, env)
		}
		return val, nil
	default:
		return "", fmt.Errorf("%s must be a string or { env = \"VAR\" }", key)
	}
}

// SFTPAddress is the host:port the server of an sftp destination listens on.
func (d *Destination) SFTPAddress() string {
	return net.JoinHostPort(d.Params["host"], cmp.Or(d.Params["port"], "22"))
}

// folder names the directory d stores in, and for sftp the server and the login
// it is reached with. Destinations of one type with equal folders share it.
func (d *Destination) folder() string {
	root := path.Clean(d.Root)
	if d.Type != "sftp" {
		return root
	}
	return fmt.Sprintf("%s on %s@%s", root, d.Params["user"], strings.ToLower(d.SFTPAddress()))
}

// rejectSharedFolders refuses two destinations of one type with one folder,
// which `status` and `offload` would count as two places.
func rejectSharedFolders(dests map[string]*Destination) error {
	first := make(map[[2]string]string, len(dests))
	for _, name := range slices.Sorted(maps.Keys(dests)) {
		key := [2]string{dests[name].Type, dests[name].folder()}
		if other, taken := first[key]; taken {
			return fmt.Errorf("destinations.%s and destinations.%s share the folder %s, which would count as two places: remove the one added last, because the older one has the records of files offloaded before. For a second copy, declare a destination under a new name with a folder of its own", other, name, key[1])
		}
		first[key] = name
	}
	return nil
}

// Verifiable reports whether `squirrel verify` re-checks this destination:
// squirrel records what it stored everywhere but in a kopia repository.
func (d *Destination) Verifiable() bool { return d.Type != "kopia" }

// CanEverGateOffload reports whether a durability push to this destination
// can ever advance its vector with a component the offload gate will accept
// — one that is content-verified, either natively or after a fingerprint
// upgrades a presence+size component. When it returns false, reason names
// the structural gap for the caller's message; it is empty when capable.
//
// The packed layout is content-verified once every object and pack behind a
// volume has a fingerprint, confirmed as it landed. So is a local mirror:
// every copy it writes is read back through BLAKE3 before it is committed, and
// `squirrel verify` re-reads them. An sftp mirror reads nothing back, and its
// paths — the volume's own file names — never go on a server command line, so
// its evidence stays presence+size. A kopia repository holds snapshots, which
// kopia expires by its own rules.
func (d *Destination) CanEverGateOffload() (bool, string) {
	if d.Type == "kopia" {
		return false, "kopia destination: kopia deletes old snapshots by its own rules, so a file that is gone from the disk disappears from the repository too"
	}
	if d.Type == "sftp" && d.Layout == LayoutMirror {
		return false, "sftp mirror destination: a push reads nothing back, and its paths are the volume's own file names, which squirrel never puts on a server command line, so no copy is fingerprinted and its evidence stays presence+size, which is not content-verified; a local mirror, or a packed sftp destination, can gate"
	}
	return true, ""
}
