package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
)

// destSchema declares the parameter schema for one destination type. The
// schema drives validation (required/optional fields, secret handling) and
// the rclone.conf rendering — for rclone-backed types, every param key here
// that resolves to a non-empty value is written verbatim to rclone.conf,
// except for "root" which is squirrel's own concept (we use it to compose
// the destination URI passed to rclone, not as an rclone backend param).
// Types with an empty rcloneType render no section, so their params stay
// out of rclone.conf entirely.
type destSchema struct {
	// rcloneType is the value written as `type = ...` in rclone.conf for
	// this destination. Empty means "no rclone remote" (the local backend
	// is addressed by absolute path; kopia drives its own binary).
	rcloneType string
	// requiredString fields must be present as plain strings and non-empty.
	requiredString []string
	// optionalString fields are passed through if set; absent is fine.
	optionalString []string
	// secretFields accept either a string literal or an inline table
	// { env = "VAR" }. The resolved literal is written to rclone.conf.
	secretFields []string
	// requiredSecret fields accept the same forms as secretFields but
	// must resolve to a non-empty value.
	requiredSecret []string
	// renderKey maps a squirrel config key to the option name rclone's
	// backend actually recognises, for the fields where squirrel's config
	// vocabulary and rclone's option schema diverge (sftp's password →
	// `pass`, b2's account_id/application_key → `account`/`key`). A key
	// absent from this map renders under its own name. Translating only at
	// the rclone boundary keeps squirrel's names in config and Params, so
	// the user-facing config surface is unaffected.
	renderKey map[string]string
	// obscure lists the config keys whose value rclone's backend requires
	// "obscured" (rclone's reversible AES obfuscation). squirrel holds the
	// plaintext and applies the transform at render time via rcloneObscure.
	obscure map[string]bool
}

// destSchemas registers every supported destination type. Adding a new type
// here is the only place that needs to change to support it end-to-end;
// validateParams and renderParams loop over the schema.
var destSchemas = map[string]destSchema{
	"local": {
		rcloneType: "",
		// root is validated separately (every type needs one) and is not
		// an rclone backend param for the local case.
	},
	"sftp": {
		// known_hosts_file points rclone at a known_hosts file so it
		// validates the server's host key before transferring; absent, rclone
		// accepts whatever host key the server presents. host_key_algorithms
		// pins the accepted host-key algorithms (rclone's space-separated
		// list). Both map straight to the rclone sftp options of the same
		// name. The unknown-field check confines them to this type.
		rcloneType:     "sftp",
		requiredString: []string{"host", "user"},
		optionalString: []string{"port", "key_file", "known_hosts_file", "host_key_algorithms"},
		secretFields:   []string{"password"},
		// rclone's sftp backend has no `password` option — it names it `pass`
		// and requires it rclone-obscured. Rendered verbatim, `password` is
		// silently ignored and rclone falls back to ssh-agent (friction log
		// F5). squirrel keeps the descriptive `password` in config and
		// translates + obscures only at render time.
		renderKey: map[string]string{"password": "pass"},
		obscure:   map[string]bool{"password": true},
	},
	"kopia": {
		// root is the local filesystem path of the kopia repository.
		// The password unlocks the repository (and creates it on first
		// use); kopia encrypts the repository contents itself, which is
		// also why a crypt block is rejected for this type.
		// verify_files_percent is the fraction of snapshot file bytes
		// `kopia snapshot verify` reads back when this destination gates
		// offload (default applied by the kopia handler when unset).
		rcloneType:     "",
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
	typ, schema, err := resolveDestinationType(raw)
	if err != nil {
		return nil, err
	}
	root, err := resolveRoot(raw)
	if err != nil {
		return nil, err
	}
	layout, err := resolveLayout(raw, typ)
	if err != nil {
		return nil, err
	}
	if err := checkEncrypted(raw, typ, layout); err != nil {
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
	verifyEvery, err := resolveVerifyEvery(raw, typ != "kopia")
	if err != nil {
		return nil, err
	}
	params, err := validateAndResolveParams(schema, raw)
	if err != nil {
		return nil, err
	}
	return &Destination{
		Name: name, Type: typ, Root: root, Layout: layout, Params: params,
		HashAlgo: hashAlgo, Concurrency: concurrency,
		PackThreshold: pack.threshold, PackSize: pack.size, ZstdLevel: pack.zstdLevel,
		VerifyEvery: verifyEvery,
	}, nil
}

// resolveDestinationType reads the required `type` key and the schema it
// selects.
func resolveDestinationType(raw map[string]any) (string, destSchema, error) {
	typ, ok := raw["type"].(string)
	if !ok || typ == "" {
		return "", destSchema{}, errors.New("type is required")
	}
	if cloudTypes[typ] {
		return "", destSchema{}, fmt.Errorf("type %q waits for squirrel's own cloud transport, which is not built yet (supported: %v)", typ, SupportedTypes())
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

// checkEncrypted validates the `encrypted` key, which an sftp destination
// has to state. Squirrel cannot encrypt yet, so only false loads.
func checkEncrypted(raw map[string]any, typ, layout string) error {
	v, ok := raw["encrypted"]
	switch {
	case !ok && typ == "sftp":
		return errors.New("encrypted is required on an sftp destination: squirrel can't encrypt yet, so set `encrypted = false`, which leaves the files readable to whoever can read the server")
	case !ok:
		return nil
	case typ == "kopia":
		return errors.New(`encrypted does not apply to type "kopia", whose repositories kopia encrypts itself`)
	}
	switch encrypted, isBool := v.(bool); {
	case !isBool:
		return errors.New("encrypted must be true or false")
	case !encrypted:
		return nil
	case layout != LayoutPacked:
		return fmt.Errorf("encrypted = true is refused: squirrel can't encrypt yet, and the %q layout cannot be encrypted at all", layout)
	}
	return errors.New("encrypted = true is refused: squirrel can't encrypt yet")
}

// resolveVerifyEvery validates the optional per-destination `verify_every`
// cadence that drives the agent's scheduled re-check of this destination's
// records (the same pass as `squirrel verify`). It is meaningful only where
// squirrel records what it stored, which a kopia repository is not. Empty
// stays zero: no per-destination cadence, an [agent] verify_every default may
// still apply.
func resolveVerifyEvery(raw map[string]any, verifiable bool) (time.Duration, error) {
	v, err := optionalString(raw, "verify_every")
	if err != nil {
		return 0, err
	}
	if v == "" {
		return 0, nil
	}
	if !verifiable {
		return 0, errors.New(`verify_every does not apply to type "kopia": squirrel keeps no records of what kopia stored to re-check`)
	}
	return parseVolumeCadence("verify_every", v)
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
		return "", errors.New("hash_algo names the hash command run on the sftp server, and a mirror runs none: squirrel hashes every file as it sends it")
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
// a present key is an error (matching how hash_algo/checkers are confined to
// their types); LayoutPacked destinations get the defaults when a key is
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

// resolveCrypt validates the optional `crypt` sub-table of a destination.
// A missing key yields nil (no encryption overlay). The two password fields
// go through the same secret resolution as destination credentials;
// password is required, password2 (the salt) is optional. Values are
// plaintext by default and squirrel obscures them into rclone's wire form
// at resolution time (retiring the manual `rclone obscure` step); a
// `obscured = true` marker keeps a pre-obscured value verbatim for configs
// written before this behaviour.
func resolveCrypt(raw map[string]any, typ string) (*Crypt, error) {
	v, ok := raw["crypt"]
	if !ok {
		return nil, nil
	}
	switch typ {
	case "local":
		return nil, errors.New(`crypt requires an rclone-remote destination; type "local" is addressed by filesystem path`)
	case "kopia":
		return nil, errors.New(`crypt requires an rclone-remote destination; type "kopia" repositories are encrypted by kopia itself`)
	}
	table, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("crypt must be a table, e.g. [destinations.<name>.crypt]")
	}
	alreadyObscured, err := cryptObscuredFlag(table)
	if err != nil {
		return nil, fmt.Errorf("crypt: %w", err)
	}
	for k := range table {
		if k != "password" && k != "password2" && k != "obscured" {
			return nil, fmt.Errorf("crypt: unknown field %q", k)
		}
	}
	password, err := resolveCryptSecret(table, "password", alreadyObscured)
	if err != nil {
		return nil, err
	}
	if password == "" {
		return nil, errors.New("crypt.password is required (plaintext by default; set `obscured = true` to supply a pre-obscured value)")
	}
	password2, err := resolveCryptSecret(table, "password2", alreadyObscured)
	if err != nil {
		return nil, err
	}
	return &Crypt{Password: password, Password2: password2}, nil
}

// errEmptyRevealedPassword refuses an obscured crypt password that decodes
// to nothing, under which rclone encrypts with an all-zero key.
var errEmptyRevealedPassword = errors.New("crypt.password: the obscured value reveals to an empty password, which rclone treats as no key at all")

// revealsEmpty reports whether obscured decodes to the empty string. A
// value that does not decode at all is left for rclone to judge.
func revealsEmpty(obscured string) bool {
	plaintext, err := rcloneReveal(obscured)
	return err == nil && plaintext == ""
}

// deriveNamingKey fills NamingKey from the plaintext behind the two stored,
// obscured passwords, so a plaintext config and a pre-obscured one derive
// the same key.
func (c *Crypt) deriveNamingKey() error {
	password, err := rcloneReveal(c.Password)
	if err != nil {
		return fmt.Errorf("crypt.password: %w", err)
	}
	if password == "" {
		return errEmptyRevealedPassword
	}
	var password2 string
	if c.Password2 != "" {
		if password2, err = rcloneReveal(c.Password2); err != nil {
			return fmt.Errorf("crypt.password2: %w", err)
		}
	}
	c.NamingKey = DeriveNamingKey(password, password2)
	return nil
}

// cryptObscuredFlag reads the optional `obscured` marker. Its default —
// false — means the password fields carry plaintext squirrel obscures
// itself; true means they already hold rclone-obscured values and must be
// passed through verbatim (the migration path for configs written before
// squirrel obscured on their behalf).
func cryptObscuredFlag(table map[string]any) (bool, error) {
	v, ok := table["obscured"]
	if !ok {
		return false, nil
	}
	b, ok := v.(bool)
	if !ok {
		// The caller wraps this with the "crypt:" prefix every other
		// resolveCrypt error carries, so the message stays bare here.
		return false, errors.New("obscured must be a boolean")
	}
	return b, nil
}

// resolveCryptSecret resolves one crypt password field (literal or
// { env = "VAR" }) and, unless it is flagged already-obscured, obscures the
// plaintext into rclone's wire form. An empty/absent field stays empty — an
// absent salt is legal, and an absent password is caught by the caller.
func resolveCryptSecret(table map[string]any, key string, alreadyObscured bool) (string, error) {
	val, err := resolveSecret(table, key)
	if err != nil {
		return "", fmt.Errorf("crypt: %w", err)
	}
	if val == "" || alreadyObscured {
		return val, nil
	}
	return rcloneObscure(val), nil
}

// validateCryptRemoteNames rejects a config where one destination's crypt
// remote name is itself a declared destination — both would render an
// rclone.conf section under the same name, and rclone would resolve the
// shared name to whichever section comes last.
func validateCryptRemoteNames(dests map[string]*Destination) error {
	names := make([]string, 0, len(dests))
	for name := range dests {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		d := dests[name]
		if d.Crypt == nil {
			continue
		}
		if _, clash := dests[d.CryptRemoteName()]; clash {
			return fmt.Errorf("destinations.%s: crypt remote name %q is already taken by another destination — rename one of them", name, d.CryptRemoteName())
		}
	}
	return nil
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
	"verify_every",
}

// validateAndResolveParams walks the schema, pulling each declared field
// out of raw and (for secrets) resolving { env = "..." } references. After
// the walk, any keys still in raw beyond {universal, schema-known} are
// unknown fields and surface as an error — strictness keeps typos from
// silently disabling a field at rclone time.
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
// before invoking rclone than have rclone fail with a more confusing
// message about a missing credential.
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

// RcloneSection returns the rclone.conf section body for this destination,
// or the empty string for type=local (which doesn't need a named remote —
// rclone treats absolute paths as local-filesystem destinations directly).
// A destination with a crypt block renders two sections: the underlying
// remote exactly as without crypt, then the crypt overlay wrapping it.
// Each rendered section ends with a trailing newline, so sections
// concatenate directly into a valid rclone.conf.
func (d *Destination) RcloneSection() string {
	schema := destSchemas[d.Type]
	if schema.rcloneType == "" {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[%s]\n", d.Name)
	fmt.Fprintf(&b, "type = %s\n", schema.rcloneType)
	// Stable ordering: required → optional → secret, alphabetical within
	// each band. Stable output makes the rendered file diffable.
	d.renderParams(&b, schema, schema.requiredString)
	d.renderParams(&b, schema, schema.optionalString)
	if d.Type == "sftp" && d.HashAlgo != "" {
		fmt.Fprintf(&b, "hashes = %s\n", d.HashAlgo)
	}
	d.renderParams(&b, schema, schema.secretFields)
	if d.Crypt != nil {
		b.WriteString("\n")
		b.WriteString(d.cryptSection())
	}
	return b.String()
}

// renderParams writes the `key = value` lines for the given band of schema
// keys present in d.Params, alphabetically for a stable render. Each key is
// emitted under rclone's own option name (schema.renderKey) and its value
// obscured when rclone's backend requires it (schema.obscure) — the two
// points where squirrel's config vocabulary and rclone's option schema
// diverge, applied here so the user-facing config surface never sees them.
func (d *Destination) renderParams(b *strings.Builder, schema destSchema, keys []string) {
	for _, key := range sortedSubset(keys) {
		v, ok := d.Params[key]
		if !ok {
			continue
		}
		if schema.obscure[key] {
			v = rcloneObscure(v)
		}
		name := key
		if renamed, ok := schema.renderKey[key]; ok {
			name = renamed
		}
		fmt.Fprintf(b, "%s = %s\n", name, v)
	}
}

// CryptRemoteName is the rclone.conf section name of the crypt overlay
// stacked on this destination. Meaningful only when Crypt is non-nil.
func (d *Destination) CryptRemoteName() string {
	return d.Name + "-crypt"
}

// RemoteRoot is the path prefix inside the destination's rclone remote
// where this destination's tree starts. For bucket-addressed backends
// (s3, b2, gcs) that is the bucket joined with the configured root:
// rclone addresses the bucket as the leading path segment, while
// squirrel's config keeps `bucket` and `root` as separate keys — a
// composition that omits the bucket makes rclone treat the first
// segment of root (or the volume name) as the bucket name and silently
// write into the wrong bucket. Other backends use root verbatim (an
// sftp root may be deliberately absolute). path.Join cleans a "/" root
// to the bare bucket.
func (d *Destination) RemoteRoot() string {
	switch d.Type {
	case "s3", "b2", "gcs":
		return path.Join(d.Params["bucket"], d.Root)
	}
	return d.Root
}

// cryptSection renders the crypt overlay remote. Its remote line bakes the
// destination root in, so transfers through the overlay address
// volume-relative paths directly. filename_encryption is fixed off: the
// overlay encrypts file contents only, and the names are squirrel's to
// choose — keyed on the append-only layouts, the volume's own paths on a
// mirror.
func (d *Destination) cryptSection() string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s]\n", d.CryptRemoteName())
	b.WriteString("type = crypt\n")
	fmt.Fprintf(&b, "remote = %s:%s\n", d.Name, d.RemoteRoot())
	b.WriteString("filename_encryption = off\n")
	b.WriteString("directory_name_encryption = false\n")
	fmt.Fprintf(&b, "password = %s\n", d.Crypt.Password)
	if d.Crypt.Password2 != "" {
		fmt.Fprintf(&b, "password2 = %s\n", d.Crypt.Password2)
	}
	return b.String()
}

func sortedSubset(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// Native reports whether squirrel writes this destination itself, through
// its own transport, in any layout: a local disk, or an sftp server without
// crypt. rclone writes every other destination but kopia.
func (d *Destination) Native() bool {
	return isNative(d.Type, d.Crypt != nil)
}

func isNative(typ string, crypt bool) bool {
	return !crypt && (typ == "local" || typ == "sftp")
}

// NativeMirror reports whether this is a mirror squirrel writes itself.
func (d *Destination) NativeMirror() bool {
	return d.Native() && isMirrorLayout(d.Layout)
}

func isMirrorLayout(layout string) bool {
	return layout != LayoutContentAddressed && layout != LayoutPacked
}

// Verifiable reports whether `squirrel verify` re-checks this destination:
// squirrel records what it stored everywhere but in a kopia repository.
func (d *Destination) Verifiable() bool { return d.Type != "kopia" }

// HidesArtifactNames reports whether this destination names its content
// objects, packs, and per-volume directories by a keyed BLAKE3 hash derived
// from its crypt passwords.
func (d *Destination) HidesArtifactNames() bool {
	return d.Crypt != nil && (d.Layout == LayoutContentAddressed || d.Layout == LayoutPacked)
}

// CanEverGateOffload reports whether a durability push to this destination
// can ever advance its vector with a component the offload gate will accept
// — one that is content-verified, either natively or after a fingerprint
// upgrades a presence+size component. When it returns false, reason names
// the structural gap for the caller's message; it is empty when capable.
//
// The packed layout advances once every object and pack behind a volume has
// a fingerprint, confirmed as it landed, and kopia's own repository
// verification is capable outright. So is a local mirror: every copy it
// writes is read back through BLAKE3 before it is committed, and `squirrel
// verify` re-reads them. An sftp mirror reads nothing back, and its paths —
// the volume's own file names — never go on a server command line, so its
// evidence stays presence+size.
func (d *Destination) CanEverGateOffload() (bool, string) {
	if d.Type == "sftp" && d.Layout == LayoutMirror {
		return false, "sftp mirror destination: a push reads nothing back, and its paths are the volume's own file names, which squirrel never puts on a server command line, so no copy is fingerprinted and its evidence stays presence+size, which is not content-verified; a local mirror, or a packed sftp destination, can gate"
	}
	return true, ""
}

// VerifyCadencedTargets marks the required targets that carry an effective
// local verify cadence — a per-destination verify_every, or the [agent]
// verify_every default applied to a verifiable destination.
// The offload gate accepts a locally-advanced fingerprint-verified
// component as content-verified only for a target in this set, so the
// provider-fingerprint evidence keeps being re-confirmed for as long as
// deletions are permitted (issue #155). A required target with no local
// destination — a peer-relayed offsite this node cannot see — is omitted;
// the responder's cadence governs it, relayed and enforced at pull time.
//
// It lives here, beside CanEverGateOffload, because both the offload
// command and the readiness query behind `squirrel status` must feed the
// gate the same set: readiness promises its totals match what an offload
// would actually move, and a divergence here would quietly break that.
func (c *Config) VerifyCadencedTargets(require []string) map[string]bool {
	var agentDefault time.Duration
	if c.Agent != nil {
		agentDefault = c.Agent.VerifyEvery
	}
	out := make(map[string]bool, len(require))
	for _, name := range require {
		d, ok := c.Destinations[name]
		if !ok || !d.Verifiable() {
			continue
		}
		eff := d.VerifyEvery
		if eff == 0 {
			eff = agentDefault
		}
		if eff > 0 {
			out[name] = true
		}
	}
	return out
}
