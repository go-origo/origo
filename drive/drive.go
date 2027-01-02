// Package drive provides filesystem and object storage abstractions for origo
// apps, inspired by Laravel Storage (go.laravel.com/storage).
//
// Importing the package registers it as an origo module: New and Run configure
// it from the DRIVE_* environment variables and fail at startup on a bad value.
// Commands store and retrieve files using their invocation ctx:
//
//	err := drive.Put(ctx, "reports/2026.csv", data)
//	raw, err := drive.Get(ctx, "reports/2026.csv")
//
// Named disks configured in Config.Disks (or DRIVE_DISKS) are selected with
// drive.Disk:
//
//	path, err := drive.Disk("public").PutFile(ctx, "avatars", "photo.png", r)
//	url, err := drive.Disk("exports").TemporaryURL(ctx, "2026.csv", 15*time.Minute)
//
// The app serves its memory and local disks itself, at the path of their BaseURL
// (/storage by default), so that URL, TemporaryURL and TemporaryUploadURL work as
// they do on S3, with no route:
//
//	upload, err := drive.TemporaryUploadURL(ctx, "avatars/1", 5*time.Minute)
//	// The frontend sends the file with upload.Method to upload.URL.
//
// A public disk answers for its public files; everything else needs a signed URL,
// and so DRIVE_SIGNING_KEY (openssl rand -base64 32). Public are all files of a
// public local disk that every user of the system may read, also those that something
// else than this package put in its Root. A route of the app at the same path, or
// beneath it, wins. One such as GET /{a}/{b}, which would hide some of the files, fails
// New: change it, or set DRIVE_BASE_URL or DRIVE_SERVE=false.
//
// Without DRIVE_BASE_URL a URL is a path, such as /storage/avatars/1. That is enough for
// a frontend on the same origin, but not for an e-mail. For a frontend on another origin:
//
//   - Set DRIVE_BASE_URL to the address of the API with a path, such as
//     https://api.example.com/storage: without it URLs have no host, and without a
//     path the app does not serve the files. The other memory and local disks use it
//     too, unless DRIVE_<NAME>_BASE_URL says otherwise. If the default disk is
//     remote, set that variable for each of them.
//   - Let the CORS settings of the app accept PUT and Content-Type from that
//     origin, or the browser refuses the upload. If web.Config.CrossOrigin is set,
//     add the origin with its AddTrustedOrigin.
//   - An upload is held to MaxFileBytes, not to web.Config.MaxBodyBytes, and may
//     take an hour as long as it never stops for 30 seconds, whatever
//     web.Config.ReadTimeout says.
//
// If a proxy strips a prefix, so that https://example.com/api/storage reaches the app as
// /storage, set DRIVE_SERVE=false and mount ServeHandler at the path the app sees.
//
// In production a reverse proxy may serve the files of a local disk instead: turn
// this off with DRIVE_SERVE=false.
//
// Built-in drivers are "memory" (default, for local development and tests) and
// "local" (sandboxed to Root with Go's os.Root and atomic temp-file renames).
// Cloud drivers are separate modules, to import in bootstrap, so this package stays
// zero-dependency. origo/drive/s3 stores files on any S3-compatible
// service: files are on disk locally with DRIVE_DRIVER=local, and in a bucket in
// production with DRIVE_DRIVER=s3 and DRIVE_URL.
package drive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/drivers"
)

// Built-in driver names accepted by DRIVE_DRIVER and DiskConfig.Driver.
const (
	Memory = "memory"
	Local  = "local"
)

// Visibility controls whether a file may be served publicly.
type Visibility string

const (
	// Private restricts access to authenticated or signed URLs (the default).
	Private Visibility = "private"
	// Public allows unauthenticated URL generation and public serving.
	Public Visibility = "public"
)

// DefaultMaxFileBytes is the default per-file size limit (50 MiB).
const DefaultMaxFileBytes int64 = 50 << 20

// FileInfo describes a stored object.
type FileInfo struct {
	Path        string     `json:"path"`
	Size        int64      `json:"size"`
	ContentType string     `json:"content_type"`
	ModTime     time.Time  `json:"mod_time"`
	Visibility  Visibility `json:"visibility"`
}

// PutOptions configures a single write or upload.
type PutOptions struct {
	ContentType  string
	Visibility   Visibility
	MaxBytes     int64
	AllowedTypes []string
}

// PutOption configures Put, PutStream, PutFile, PutUpload, and TemporaryUploadURL.
type PutOption func(*PutOptions)

// WithContentType sets the explicit MIME type stored with the file.
func WithContentType(ct string) PutOption {
	return func(o *PutOptions) { o.ContentType = ct }
}

// WithVisibility overrides the disk's default visibility for this file.
func WithVisibility(vis Visibility) PutOption {
	return func(o *PutOptions) { o.Visibility = vis }
}

// WithMaxBytes caps the number of bytes accepted for this write (cannot exceed
// Config.MaxFileBytes when that limit is positive).
func WithMaxBytes(n int64) PutOption {
	return func(o *PutOptions) { o.MaxBytes = n }
}

// WithAllowedTypes restricts writes to sniffed MIME types matching any entry
// (exact types like "image/png" or wildcards like "image/*").
func WithAllowedTypes(types ...string) PutOption {
	return func(o *PutOptions) { o.AllowedTypes = append(o.AllowedTypes, types...) }
}

// ListOptions configures List.
type ListOptions struct {
	Recursive bool
}

// ListOption configures List calls.
type ListOption func(*ListOptions)

// Recursive includes files in nested subdirectories when listing.
func Recursive() ListOption {
	return func(o *ListOptions) { o.Recursive = true }
}

// Store is the storage backend contract implemented by built-in and external
// drivers. Paths passed to Store methods are already validated by cleanPath
// (and prefixes by cleanPrefix). A Store implementing io.Closer is closed by
// Module.Stop when opened by a Driver.
type Store interface {
	Put(ctx context.Context, path string, r io.Reader, opts PutOptions) error
	Open(ctx context.Context, path string) (io.ReadCloser, FileInfo, error)
	Stat(ctx context.Context, path string) (FileInfo, error)
	Delete(ctx context.Context, path string) error
	List(ctx context.Context, prefix string, recursive bool) ([]FileInfo, error)
	SetVisibility(ctx context.Context, path string, vis Visibility) error
}

// Driver opens an external Store for a URL without connecting: inspection
// commands such as route:list open it too. No error or warning of its functions
// may quote the URL or a variable. Open or OpenVars is required.
type Driver struct {
	Name string
	Open func(url string) (Store, error)
	// Vars are the variables without the DRIVE_ prefix that the driver reads,
	// such as AWS_ACCESS_KEY_ID, for OpenVars.
	Vars []string
	// OpenVars replaces Open when not nil. vars holds the non-empty Vars, from
	// the process environment or the .env file. New, env:check and deploy:check
	// also call it, and close the Store again, to report a missing variable.
	OpenVars func(url string, vars map[string]string) (Store, error)
	// Validate checks url without side effects, so that New, env:check and
	// deploy:check report a bad DRIVE_URL before any Start. An empty url is
	// always refused: Validate then gets "" and its error should show the
	// expected form. Nil only requires a non-empty url.
	Validate func(url string) error
	// Deploy returns deploy:check warnings for a valid url, such as a clear-text
	// endpoint; each follows the disk's label ("DRIVE_DRIVER: "). Nil warns
	// about nothing.
	Deploy func(url string) []string
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = drive.RegisterDriver(drive.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

func (d *Driver) vars(env *origo.Env) map[string]string {
	vars := make(map[string]string, len(d.Vars))
	for _, name := range d.Vars {
		if v, _ := env.Global(name); v != "" {
			vars[name] = v
		}
	}
	return vars
}

func (d *Driver) open(rawURL string, env *origo.Env) (Store, error) {
	if d.OpenVars != nil {
		return d.OpenVars(rawURL, d.vars(env))
	}
	return d.Open(rawURL)
}

// DiskConfig configures one named disk in Config.Disks.
type DiskConfig struct {
	Driver     string
	Root       string
	URL        string
	BaseURL    string
	Visibility Visibility
	Store      Store
	// DisableServe keeps the app from serving this disk (DRIVE_<NAME>_SERVE=false).
	DisableServe bool
}

// Config is the drive module configuration. Override it in bootstrap with
// origo.Section[drive.Config](cfg).
type Config struct {
	// Driver selects the default disk driver (DRIVE_DRIVER): Memory (default),
	// Local, or the name of one of Drivers.
	Driver string
	// Root is the root directory when Driver is Local (DRIVE_ROOT):
	// storage/app/private by default. Each of Disks needs a root of its own.
	Root string
	// URL is the driver connection address for external Drivers (DRIVE_URL).
	URL string
	// BaseURL is the public URL prefix for URL and local signed URLs (DRIVE_BASE_URL).
	// The app serves a memory or local disk at its path, and at /storage when it is
	// empty; it does not serve one whose BaseURL has no path. Where it serves this
	// disk, Disks without a BaseURL share it.
	BaseURL string
	// DisableServe keeps the app from serving any disk (DRIVE_SERVE=false), such as
	// when a reverse proxy does.
	DisableServe bool
	// Visibility is the default visibility for new files (DRIVE_VISIBILITY):
	// Private (default) or Public.
	Visibility Visibility
	// Disks defines additional named disks selected with Disk(name).
	// Environment variables: DRIVE_DISKS=public,exports with DRIVE_<NAME>_DRIVER,
	// DRIVE_<NAME>_ROOT, DRIVE_<NAME>_URL, DRIVE_<NAME>_BASE_URL,
	// DRIVE_<NAME>_VISIBILITY, and DRIVE_<NAME>_SERVE.
	Disks map[string]DiskConfig
	// SigningKey is a base64-encoded 32-byte HMAC-SHA256 key for local
	// TemporaryURL and TemporaryUploadURL (DRIVE_SIGNING_KEY).
	SigningKey string
	// PreviousSigningKeys are older keys still accepted when verifying signed
	// URLs, for zero-downtime rotation (DRIVE_PREVIOUS_SIGNING_KEYS).
	PreviousSigningKeys []string
	// MaxFileBytes caps per-file writes (DRIVE_MAX_FILE_BYTES). 0 selects
	// DefaultMaxFileBytes.
	MaxFileBytes int64
	// Drivers are additional external drivers besides Memory and Local.
	// Importing the package of one adds it. Append one of the app's own, which
	// replaces an imported one with its name.
	Drivers []Driver
	// Store replaces the default disk with a custom Store (such as drivetest.Fake).
	// Whoever sets it closes it.
	Store Store
	// Now sets the clock for timestamps and signed URL expiry. Nil uses core.Now
	// (the app's clock: origo.Config.Clock / origotest.FreezeTime).
	Now func() time.Time

	// env reads Driver.Vars: the drivers are only known after Configure.
	env *origo.Env
}

var module = origo.Register(origo.Module[Config, *state]{
	Name: "drive",
	Default: Config{
		Driver:       Memory,
		Root:         "storage/app/private",
		Visibility:   Private,
		MaxFileBytes: DefaultMaxFileBytes,
	},
	Env: func(c *Config, env *origo.Env) {
		c.env = env
		c.Driver = env.String("DRIVER", c.Driver)
		c.Root = env.String("ROOT", c.Root)
		c.URL = env.String("URL", c.URL)
		c.BaseURL = env.String("BASE_URL", c.BaseURL)
		c.Visibility = Visibility(env.String("VISIBILITY", string(c.Visibility)))
		c.DisableServe = !env.Bool("SERVE", !c.DisableServe)
		c.SigningKey = env.String("SIGNING_KEY", c.SigningKey)
		if keys := env.List("PREVIOUS_SIGNING_KEYS"); keys != nil {
			c.PreviousSigningKeys = keys
		}
		c.MaxFileBytes = env.Int64("MAX_FILE_BYTES", c.MaxFileBytes)
		for _, name := range env.List("DISKS") {
			if c.Disks == nil {
				c.Disks = map[string]DiskConfig{}
			}
			prefix := strings.ToUpper(name) + "_"
			dc := c.Disks[name]
			dc.Driver = env.String(prefix+"DRIVER", dc.Driver)
			dc.Root = env.String(prefix+"ROOT", dc.Root)
			dc.URL = env.String(prefix+"URL", dc.URL)
			dc.BaseURL = env.String(prefix+"BASE_URL", dc.BaseURL)
			dc.Visibility = Visibility(env.String(prefix+"VISIBILITY", string(dc.Visibility)))
			dc.DisableServe = !env.Bool(prefix+"SERVE", !dc.DisableServe)
			c.Disks[name] = dc
		}
	},
	Validate: validate,
	Start:    start,
	Stop:     stop,
	Mounts:   mounts,
	Deploy:   deploy,
	Describe: describe,
})

type diskEntry struct {
	store      Store
	closer     io.Closer
	visibility Visibility
	baseURL    string
	mount      string // the path the app serves the disk at, or ""
	desc       string
}

// serve sets where the app serves e, when only the app can: at the path of its
// BaseURL, or of baseURL without one.
func (e *diskEntry) serve(disabled bool, baseURL string) {
	if _, own := e.store.(ownStore); !own || disabled {
		return
	}
	if e.baseURL == "" {
		e.baseURL = baseURL
	}
	e.mount = mountPath(e.baseURL)
}

type state struct {
	defaultDisk  diskEntry
	disks        map[string]diskEntry
	signingKeys  [][]byte
	maxFileBytes int64
	rawNow       func() time.Time
	now          func(context.Context) time.Time
}

func (st *state) lookupDisk(name string) (diskEntry, bool) {
	if name == "" {
		return st.defaultDisk, true
	}
	e, ok := st.disks[name]
	return e, ok
}

func clockOf(now func() time.Time) func(context.Context) time.Time {
	if now == nil {
		return core.Now
	}
	return func(context.Context) time.Time { return now() }
}

func validDiskName(name string) bool {
	return name != "" && len(name) <= 32 && name[0] >= 'a' && name[0] <= 'z' &&
		strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

func validVisibility(v Visibility) bool {
	return v == "" || v == Private || v == Public
}

func findDriver(name string, from []Driver) (*Driver, bool) {
	for i := range from {
		if from[i].Name == name {
			return &from[i], true
		}
	}
	return nil, false
}

// validateDiskConfig checks the disk called name, or the default one when empty.
func validateDiskConfig(name string, dc DiskConfig, from []Driver, env *origo.Env) error {
	label, prefix := "default disk", "DRIVE_"
	if name != "" {
		label, prefix = "disk "+name, "DRIVE_"+strings.ToUpper(name)+"_"
	}
	var errs []error
	if !validVisibility(dc.Visibility) {
		errs = append(errs, fmt.Errorf("%s: visibility must be private or public", label))
	}
	if dc.BaseURL != "" {
		if u, err := url.Parse(dc.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("%s: BaseURL must be an http or https URL", label))
		}
	}
	if dc.Store != nil {
		return errors.Join(errs...)
	}
	driver := dc.Driver
	if driver == "" {
		driver = Memory
	}
	switch driver {
	case Memory:
	case Local:
		if dc.Root == "" {
			errs = append(errs, fmt.Errorf("%s: driver is local but Root is not set: set %sROOT", label, prefix))
		}
	default:
		d, ok := findDriver(driver, from)
		if !ok {
			errs = append(errs, fmt.Errorf("%s: unknown driver %q: %s", label, driver, drivers.Import("drive", driver, "s3")))
		} else if err := d.validate(dc.URL, env); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", label, err))
		}
	}
	return errors.Join(errs...)
}

func (d *Driver) validate(rawURL string, env *origo.Env) error {
	if d.Open == nil && d.OpenVars == nil {
		return fmt.Errorf("driver %q has nil Open", d.Name)
	}
	if d.OpenVars != nil && env == nil {
		return fmt.Errorf("driver %q cannot read its variables: set the fields of origo.Section[drive.Config](cfg) instead of replacing the whole Config", d.Name)
	}
	vars := d.vars(env) // read before any error, for env:check to list them
	if d.Validate != nil {
		err := d.Validate(rawURL)
		if err != nil && rawURL == "" {
			return fmt.Errorf("driver %q requires a URL: %w", d.Name, err)
		}
		if err != nil {
			return err
		}
	}
	if rawURL == "" {
		return fmt.Errorf("driver %q requires a URL", d.Name)
	}
	if d.OpenVars == nil {
		return nil
	}
	store, err := d.OpenVars(rawURL, vars)
	if err != nil {
		return err
	}
	if c, ok := store.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func validate(cfg Config) error {
	var errs []error
	if cfg.MaxFileBytes < 0 {
		errs = append(errs, errors.New("DRIVE_MAX_FILE_BYTES must not be negative"))
	}
	if cfg.SigningKey != "" {
		if _, err := decodeSigningKey(cfg.SigningKey); err != nil {
			errs = append(errs, errors.New("DRIVE_SIGNING_KEY: "+err.Error()))
		}
	}
	for i, k := range cfg.PreviousSigningKeys {
		if _, err := decodeSigningKey(k); err != nil {
			errs = append(errs, fmt.Errorf("DRIVE_PREVIOUS_SIGNING_KEYS[%d]: %s", i, err.Error()))
		}
	}
	def := DiskConfig{
		Driver:     cfg.Driver,
		Root:       cfg.Root,
		URL:        cfg.URL,
		BaseURL:    cfg.BaseURL,
		Visibility: cfg.Visibility,
		Store:      cfg.Store,
	}
	if err := validateDiskConfig("", def, cfg.Drivers, cfg.env); err != nil {
		errs = append(errs, err)
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Disks)) {
		if !validDiskName(name) {
			errs = append(errs, fmt.Errorf("disk name %q must be lower case letters, digits and _, starting with a letter, at most 32 bytes", name))
			continue
		}
		if err := validateDiskConfig(name, cfg.Disks[name], cfg.Drivers, cfg.env); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func openDisk(dc DiskConfig, from []Driver, env *origo.Env, now func(context.Context) time.Time) (diskEntry, error) {
	vis := dc.Visibility
	if vis == "" {
		vis = Private
	}
	if dc.Store != nil {
		return diskEntry{store: dc.Store, visibility: vis, baseURL: dc.BaseURL, desc: "custom"}, nil
	}
	driver := dc.Driver
	if driver == "" {
		driver = Memory
	}
	switch driver {
	case Memory:
		return diskEntry{store: newMemoryStore(now), visibility: vis, baseURL: dc.BaseURL, desc: Memory}, nil
	case Local:
		l, err := openLocal(dc.Root)
		if err != nil {
			return diskEntry{}, err
		}
		return diskEntry{store: l, closer: l, visibility: vis, baseURL: dc.BaseURL, desc: fmt.Sprintf("local (%s)", dc.Root)}, nil
	default:
		d, ok := findDriver(driver, from)
		if !ok {
			return diskEntry{}, fmt.Errorf("unknown drive driver %q", driver)
		}
		s, err := d.open(dc.URL, env)
		if err != nil {
			return diskEntry{}, err
		}
		cl, _ := s.(io.Closer)
		return diskEntry{store: s, closer: cl, visibility: vis, baseURL: dc.BaseURL, desc: d.Name}, nil
	}
}

func start(cfg Config) (*state, error) {
	now := clockOf(cfg.Now)
	var keys [][]byte
	if cfg.SigningKey != "" {
		k, err := decodeSigningKey(cfg.SigningKey)
		if err != nil {
			return nil, errors.New("DRIVE_SIGNING_KEY: " + err.Error())
		}
		keys = append(keys, k)
	}
	for _, raw := range cfg.PreviousSigningKeys {
		k, err := decodeSigningKey(raw)
		if err != nil {
			return nil, errors.New("DRIVE_PREVIOUS_SIGNING_KEYS: " + err.Error())
		}
		keys = append(keys, k)
	}
	maxBytes := cfg.MaxFileBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxFileBytes
	}
	st := &state{
		disks:        make(map[string]diskEntry, len(cfg.Disks)),
		signingKeys:  keys,
		maxFileBytes: maxBytes,
		rawNow:       cfg.Now,
		now:          now,
	}
	cleanup := func() { _ = stop(context.Background(), st) }

	def := DiskConfig{
		Driver:     cfg.Driver,
		Root:       cfg.Root,
		URL:        cfg.URL,
		BaseURL:    cfg.BaseURL,
		Visibility: cfg.Visibility,
		Store:      cfg.Store,
	}
	entry, err := openDisk(def, cfg.Drivers, cfg.env, now)
	if err != nil {
		return nil, err
	}
	entry.serve(cfg.DisableServe, defaultBaseURL)
	st.defaultDisk = entry
	// The other disks the app serves are on the host of the default one.
	baseURL := defaultBaseURL
	if entry.mount != "" {
		baseURL = entry.baseURL
	}

	for _, name := range slices.Sorted(maps.Keys(cfg.Disks)) {
		e, err := openDisk(cfg.Disks[name], cfg.Drivers, cfg.env, now)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("disk %s: %w", name, err)
		}
		e.serve(cfg.DisableServe || cfg.Disks[name].DisableServe, baseURL)
		st.disks[name] = e
	}
	return st, nil
}

func stop(_ context.Context, st *state) error {
	var errs []error
	if st.defaultDisk.closer != nil {
		errs = append(errs, st.defaultDisk.closer.Close())
	}
	for _, name := range slices.Sorted(maps.Keys(st.disks)) {
		if c := st.disks[name].closer; c != nil {
			errs = append(errs, c.Close())
		}
	}
	return errors.Join(errs...)
}

func describe(st *state) string {
	if len(st.disks) == 0 {
		return st.defaultDisk.desc
	}
	names := slices.Sorted(maps.Keys(st.disks))
	return st.defaultDisk.desc + " (disks: " + strings.Join(names, ", ") + ")"
}

func deploy(cfg Config) []string {
	var warns []string
	checkDisk := func(label, driver, rawURL, baseURL string, hasStore bool) {
		if !hasStore && (driver == "" || driver == Memory) {
			warns = append(warns, label+" uses the memory driver: files are lost on restart and not shared across instances")
		}
		if d, ok := findDriver(driver, cfg.Drivers); ok && !hasStore && d.Deploy != nil {
			for _, w := range d.Deploy(rawURL) {
				warns = append(warns, label+": "+w)
			}
		}
		if baseURL != "" {
			if u, err := url.Parse(baseURL); err == nil && strings.EqualFold(u.Scheme, "http") {
				warns = append(warns, label+" BaseURL uses plain http instead of https")
			}
		}
	}
	signs := false
	checkServed := func(label string, dc DiskConfig, shared bool) {
		_, own := dc.Store.(ownStore)
		if !own && (dc.Store != nil || dc.Driver != "" && dc.Driver != Memory && dc.Driver != Local) {
			return
		}
		served := !cfg.DisableServe && !dc.DisableServe
		if served && dc.BaseURL != "" && mountPath(dc.BaseURL) == "" {
			warns = append(warns, label+" BaseURL has no path, so the app does not serve its files: add one, such as /storage, or turn serving off")
		}
		if served && dc.BaseURL == "" && !shared && dc.Driver == Local {
			warns = append(warns, label+": URLs of its files have no host, so they work only for a frontend on the same origin and not in an e-mail: set DRIVE_BASE_URL")
		}
		signs = signs || served || dc.BaseURL != ""
	}
	checkDisk("DRIVE_DRIVER", cfg.Driver, cfg.URL, cfg.BaseURL, cfg.Store != nil)
	checkServed("DRIVE_DRIVER", DiskConfig{Driver: cfg.Driver, BaseURL: cfg.BaseURL, Store: cfg.Store}, false)
	// The other disks share the BaseURL of a default disk that the app serves.
	shared := (cfg.Driver == Local || cfg.Driver == Memory) && cfg.Store == nil && !cfg.DisableServe && mountPath(cfg.BaseURL) != ""
	for _, name := range slices.Sorted(maps.Keys(cfg.Disks)) {
		dc := cfg.Disks[name]
		checkDisk("DRIVE_"+strings.ToUpper(name)+"_DRIVER", dc.Driver, dc.URL, dc.BaseURL, dc.Store != nil)
		checkServed("DRIVE_"+strings.ToUpper(name)+"_DRIVER", dc, shared)
	}
	if signs && cfg.SigningKey == "" {
		warns = append(warns, "DRIVE_SIGNING_KEY is not set: TemporaryURL and TemporaryUploadURL on local disks will fail")
	}
	return warns
}

// DiskRef targets a named disk from Config.Disks (or the default disk when empty).
// DiskRef is an immutable value safe to reuse across requests.
type DiskRef struct {
	name string
}

// Disk returns a handle targeting the named disk configured in Config.Disks.
func Disk(name string) DiskRef { return DiskRef{name: name} }

func (d DiskRef) resolve(ctx context.Context) (*state, diskEntry, error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, diskEntry{}, err
	}
	entry, ok := st.lookupDisk(d.name)
	if !ok {
		return nil, diskEntry{}, fail(ErrUnknownDisk, d.name, "disk", "", fmt.Sprintf("disk %q is not configured", d.name), nil)
	}
	return st, entry, nil
}

// Put writes data to path on the default disk.
func Put(ctx context.Context, path string, data []byte, opts ...PutOption) error {
	return (DiskRef{}).Put(ctx, path, data, opts...)
}

// Put writes data to path on d.
func (d DiskRef) Put(ctx context.Context, path string, data []byte, opts ...PutOption) error {
	return d.PutStream(ctx, path, bytes.NewReader(data), opts...)
}

// PutStream writes r to path on the default disk.
func PutStream(ctx context.Context, path string, r io.Reader, opts ...PutOption) error {
	return (DiskRef{}).PutStream(ctx, path, r, opts...)
}

// PutStream writes r to path on d, enforcing size and optional MIME-type checks.
func (d DiskRef) PutStream(ctx context.Context, p string, r io.Reader, opts ...PutOption) error {
	if r == nil {
		return fail(ErrInvalidPath, d.name, "put", p, "reader is nil", nil)
	}
	clean, err := cleanPath(p)
	if err != nil {
		return err
	}
	st, entry, err := d.resolve(ctx)
	if err != nil {
		return err
	}
	po := PutOptions{Visibility: entry.visibility, MaxBytes: st.maxFileBytes}
	for _, fn := range opts {
		if fn != nil {
			fn(&po)
		}
	}
	return st.putEntry(ctx, d.name, entry, clean, r, po)
}

func (st *state) putEntry(ctx context.Context, diskName string, entry diskEntry, clean string, r io.Reader, po PutOptions) error {
	if !validVisibility(po.Visibility) {
		return fail(ErrInvalidPath, diskName, "put", clean, "visibility must be private or public", nil)
	}
	if po.Visibility == "" {
		po.Visibility = entry.visibility
	}
	if st.maxFileBytes > 0 && (po.MaxBytes <= 0 || po.MaxBytes > st.maxFileBytes) {
		po.MaxBytes = st.maxFileBytes
	}
	if po.ContentType != "" {
		if _, _, err := mime.ParseMediaType(po.ContentType); err != nil {
			return fail(ErrInvalidPath, diskName, "put", clean, "invalid ContentType", err)
		}
	}

	// Sniff the first 512 bytes when AllowedTypes is set or ContentType is unset.
	src := r
	if len(po.AllowedTypes) > 0 || po.ContentType == "" {
		var head [512]byte
		n, eof, readErr := readHead(r, head[:])
		if readErr != nil {
			return fail(nil, diskName, "put", clean, "read stream", readErr)
		}
		sniffed := detectMIME(clean, head[:n])
		if len(po.AllowedTypes) > 0 && !mimeAllowed(sniffed, po.AllowedTypes) {
			return fail(ErrDisallowedType, diskName, "put", clean, fmt.Sprintf("content type %q is not allowed", sniffed), nil)
		}
		if po.ContentType == "" {
			po.ContentType = sniffed
		}
		if eof {
			src = bytes.NewReader(head[:n])
		} else {
			src = io.MultiReader(bytes.NewReader(head[:n]), r)
		}
	}
	return entry.store.Put(ctx, clean, src, po)
}

// readHead reads up to len(buf) bytes from r without conflating a clean short
// io.EOF with a reader's own io.ErrUnexpectedEOF (such as a truncated HTTP body).
func readHead(r io.Reader, buf []byte) (n int, eof bool, err error) {
	for n < len(buf) {
		m, rerr := r.Read(buf[n:])
		n += m
		if rerr == io.EOF {
			return n, true, nil
		}
		if rerr != nil {
			return n, false, rerr
		}
	}
	return n, false, nil
}

// PutFile writes r into dir on the default disk under a generated collision-free
// filename preserving a safe extension from originalName, returning its path.
func PutFile(ctx context.Context, dir, originalName string, r io.Reader, opts ...PutOption) (string, error) {
	return (DiskRef{}).PutFile(ctx, dir, originalName, r, opts...)
}

// PutFile writes r into dir on d under a generated collision-free filename.
func (d DiskRef) PutFile(ctx context.Context, dir, originalName string, r io.Reader, opts ...PutOption) (string, error) {
	p, err := randomFilename(dir, originalName)
	if err != nil {
		return "", err
	}
	if err := d.PutStream(ctx, p, r, opts...); err != nil {
		return "", err
	}
	return p, nil
}

// Get reads the entire file at path from the default disk.
func Get(ctx context.Context, path string) ([]byte, error) {
	return (DiskRef{}).Get(ctx, path)
}

// Get reads the entire file at path from d (capped at Config.MaxFileBytes when positive).
func (d DiskRef) Get(ctx context.Context, p string) ([]byte, error) {
	clean, err := cleanPath(p)
	if err != nil {
		return nil, err
	}
	st, entry, err := d.resolve(ctx)
	if err != nil {
		return nil, err
	}
	rc, _, err := entry.store.Open(ctx, clean)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return readLimited(rc, st.maxFileBytes, d.name, "get", clean)
}

// Open streams path from the default disk. The caller must close the reader.
func Open(ctx context.Context, path string) (io.ReadCloser, FileInfo, error) {
	return (DiskRef{}).Open(ctx, path)
}

// Open streams path from d. The caller must close the reader.
func (d DiskRef) Open(ctx context.Context, p string) (io.ReadCloser, FileInfo, error) {
	clean, err := cleanPath(p)
	if err != nil {
		return nil, FileInfo{}, err
	}
	_, entry, err := d.resolve(ctx)
	if err != nil {
		return nil, FileInfo{}, err
	}
	return entry.store.Open(ctx, clean)
}

// Stat returns metadata for path on the default disk.
func Stat(ctx context.Context, path string) (FileInfo, error) {
	return (DiskRef{}).Stat(ctx, path)
}

// Stat returns metadata for path on d.
func (d DiskRef) Stat(ctx context.Context, p string) (FileInfo, error) {
	clean, err := cleanPath(p)
	if err != nil {
		return FileInfo{}, err
	}
	_, entry, err := d.resolve(ctx)
	if err != nil {
		return FileInfo{}, err
	}
	return entry.store.Stat(ctx, clean)
}

// Exists reports whether path exists on the default disk.
func Exists(ctx context.Context, path string) (bool, error) {
	return (DiskRef{}).Exists(ctx, path)
}

// Exists reports whether path exists on d.
func (d DiskRef) Exists(ctx context.Context, p string) (bool, error) {
	_, err := d.Stat(ctx, p)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Missing reports whether path does not exist on the default disk.
func Missing(ctx context.Context, path string) (bool, error) {
	return (DiskRef{}).Missing(ctx, path)
}

// Missing reports whether path does not exist on d.
func (d DiskRef) Missing(ctx context.Context, p string) (bool, error) {
	ok, err := d.Exists(ctx, p)
	return !ok, err
}

// Delete removes one or more paths from the default disk. Missing paths are ignored.
func Delete(ctx context.Context, paths ...string) error {
	return (DiskRef{}).Delete(ctx, paths...)
}

// Delete removes one or more paths from d. Missing paths are ignored.
func (d DiskRef) Delete(ctx context.Context, paths ...string) error {
	_, entry, err := d.resolve(ctx)
	if err != nil {
		return err
	}
	cleaned := make([]string, len(paths))
	for i, p := range paths {
		c, err := cleanPath(p)
		if err != nil {
			return err
		}
		cleaned[i] = c
	}
	for _, c := range cleaned {
		if err := entry.store.Delete(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

// DeleteDirectory deletes all files under prefix on the default disk.
func DeleteDirectory(ctx context.Context, prefix string) error {
	return (DiskRef{}).DeleteDirectory(ctx, prefix)
}

// DeleteDirectory deletes all files under prefix on d.
func (d DiskRef) DeleteDirectory(ctx context.Context, prefix string) error {
	files, err := d.List(ctx, prefix, Recursive())
	if err != nil {
		return err
	}
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	return d.Delete(ctx, paths...)
}

// List lists files under prefix on the default disk.
func List(ctx context.Context, prefix string, opts ...ListOption) ([]FileInfo, error) {
	return (DiskRef{}).List(ctx, prefix, opts...)
}

// List lists files under prefix on d.
func (d DiskRef) List(ctx context.Context, prefix string, opts ...ListOption) ([]FileInfo, error) {
	clean, err := cleanPrefix(prefix)
	if err != nil {
		return nil, err
	}
	_, entry, err := d.resolve(ctx)
	if err != nil {
		return nil, err
	}
	var lo ListOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&lo)
		}
	}
	return entry.store.List(ctx, clean, lo.Recursive)
}

// Copy copies from to to on the default disk, preserving Visibility and, on
// stores that keep it (such as MemoryStore), ContentType; LocalStore derives
// ContentType from the destination path extension and content.
func Copy(ctx context.Context, from, to string) error {
	return (DiskRef{}).Copy(ctx, from, to)
}

// Copy copies from to to on d, preserving Visibility and, on stores that keep
// it (such as MemoryStore), ContentType; LocalStore derives ContentType from
// the destination path extension and content.
func (d DiskRef) Copy(ctx context.Context, from, to string) error {
	cleanFrom, err := cleanPath(from)
	if err != nil {
		return err
	}
	cleanTo, err := cleanPath(to)
	if err != nil {
		return err
	}
	st, entry, err := d.resolve(ctx)
	if err != nil {
		return err
	}
	return d.copyEntry(ctx, st, entry, cleanFrom, cleanTo)
}

func (d DiskRef) copyEntry(ctx context.Context, st *state, entry diskEntry, cleanFrom, cleanTo string) error {
	if s, ok := entry.store.(*MemoryStore); ok {
		return s.copy(ctx, cleanFrom, cleanTo, st.maxFileBytes)
	}
	return copyFile(ctx, entry.store, cleanFrom, cleanTo, st.maxFileBytes)
}

// copyFile copies from to to on s by reading it, up to maxBytes when positive.
func copyFile(ctx context.Context, s Store, from, to string, maxBytes int64) error {
	rc, info, err := s.Open(ctx, from)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	return s.Put(ctx, to, rc, PutOptions{
		ContentType: info.ContentType,
		Visibility:  info.Visibility,
		MaxBytes:    maxBytes,
	})
}

// Move moves from to to on the default disk, preserving Visibility and, on
// stores that keep it (such as MemoryStore), ContentType; LocalStore derives
// ContentType from the destination path extension and content.
func Move(ctx context.Context, from, to string) error {
	return (DiskRef{}).Move(ctx, from, to)
}

// Move moves from to to on d, preserving Visibility and, on stores that keep it
// (such as MemoryStore), ContentType; LocalStore derives ContentType from the
// destination path extension and content. Memory disks move the entry without
// copying. Local disks rename a regular file on Unix when it has no other hard
// link. Every other move copies the file and then deletes from.
func (d DiskRef) Move(ctx context.Context, from, to string) error {
	cleanFrom, err := cleanPath(from)
	if err != nil {
		return err
	}
	cleanTo, err := cleanPath(to)
	if err != nil {
		return err
	}
	if cleanFrom == cleanTo {
		return nil
	}
	st, entry, err := d.resolve(ctx)
	if err != nil {
		return err
	}
	switch s := entry.store.(type) {
	case *MemoryStore:
		return s.move(ctx, cleanFrom, cleanTo, st.maxFileBytes)
	case *LocalStore:
		return s.move(ctx, cleanFrom, cleanTo, st.maxFileBytes)
	default:
		if err := d.copyEntry(ctx, st, entry, cleanFrom, cleanTo); err != nil {
			return err
		}
		return entry.store.Delete(ctx, cleanFrom)
	}
}

// SetVisibility changes the visibility of path on the default disk.
func SetVisibility(ctx context.Context, path string, vis Visibility) error {
	return (DiskRef{}).SetVisibility(ctx, path, vis)
}

// SetVisibility changes the visibility of path on d.
func (d DiskRef) SetVisibility(ctx context.Context, p string, vis Visibility) error {
	clean, err := cleanPath(p)
	if err != nil {
		return err
	}
	if vis != Private && vis != Public {
		return fail(ErrInvalidPath, d.name, "visibility", clean, "visibility must be private or public", nil)
	}
	_, entry, err := d.resolve(ctx)
	if err != nil {
		return err
	}
	return entry.store.SetVisibility(ctx, clean, vis)
}

// URL returns the public URL for path on the default disk. It fails with
// ErrUnsupported if the disk has no BaseURL (one the app does not serve) or is not
// Public.
func URL(ctx context.Context, path string) (string, error) {
	return (DiskRef{}).URL(ctx, path)
}

// URL returns the public URL for path on d. It fails with ErrUnsupported if d
// has no BaseURL or is not Public.
func (d DiskRef) URL(ctx context.Context, p string) (string, error) {
	clean, err := cleanPath(p)
	if err != nil {
		return "", err
	}
	st, entry, err := d.resolve(ctx)
	if err != nil {
		return "", err
	}
	if entry.baseURL == "" {
		return "", fail(ErrUnsupported, d.name, "url", clean, "disk has no BaseURL", nil)
	}
	if entry.visibility != Public {
		return "", fail(ErrUnsupported, d.name, "url", clean, "cannot build public URL for private disk; use TemporaryURL", nil)
	}
	if err := st.servable(entry, d.name, "url", clean); err != nil {
		return "", err
	}
	raw, err := joinBaseURL(entry.baseURL, clean)
	if err != nil {
		return "", fail(ErrUnsupported, d.name, "url", clean, "invalid BaseURL", nil)
	}
	if d.name != "" {
		if _, isSigner := entry.store.(Signer); !isSigner {
			u, _ := url.Parse(raw)
			q := u.Query()
			q.Set("disk", d.name)
			u.RawQuery = q.Encode()
			return u.String(), nil
		}
	}
	return raw, nil
}

// TemporaryURL returns a time-limited signed download URL for path on the default disk.
func TemporaryURL(ctx context.Context, path string, ttl time.Duration, opts ...URLOption) (string, error) {
	return (DiskRef{}).TemporaryURL(ctx, path, ttl, opts...)
}

// TemporaryURL returns a time-limited signed download URL for path on d.
func (d DiskRef) TemporaryURL(ctx context.Context, p string, ttl time.Duration, opts ...URLOption) (string, error) {
	clean, err := cleanPath(p)
	if err != nil {
		return "", err
	}
	if ttl <= 0 {
		return "", fail(ErrInvalidPath, d.name, "temporary_url", clean, "ttl must be positive", nil)
	}
	st, entry, err := d.resolve(ctx)
	if err != nil {
		return "", err
	}
	var uo URLOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&uo)
		}
	}
	if s, ok := entry.store.(Signer); ok {
		return s.TemporaryURL(ctx, clean, ttl, uo)
	}
	signed, _, err := st.signLocalURL(entry, grant{
		method: "GET", disk: d.name, path: clean,
		contentType: uo.ContentType, download: uo.DownloadFilename, inline: uo.InlineFilename,
	}, ttl, st.now(ctx))
	return signed, err
}

// TemporaryUploadURL returns a time-limited signed direct PUT upload URL for
// path on the default disk.
func TemporaryUploadURL(ctx context.Context, path string, ttl time.Duration, opts ...PutOption) (SignedUpload, error) {
	return (DiskRef{}).TemporaryUploadURL(ctx, path, ttl, opts...)
}

// TemporaryUploadURL returns a time-limited signed direct PUT upload URL for path on d.
func (d DiskRef) TemporaryUploadURL(ctx context.Context, p string, ttl time.Duration, opts ...PutOption) (SignedUpload, error) {
	clean, err := cleanPath(p)
	if err != nil {
		return SignedUpload{}, err
	}
	if ttl <= 0 {
		return SignedUpload{}, fail(ErrInvalidPath, d.name, "temporary_upload_url", clean, "ttl must be positive", nil)
	}
	st, entry, err := d.resolve(ctx)
	if err != nil {
		return SignedUpload{}, err
	}
	po := PutOptions{Visibility: entry.visibility, MaxBytes: st.maxFileBytes}
	for _, fn := range opts {
		if fn != nil {
			fn(&po)
		}
	}
	if !validVisibility(po.Visibility) {
		return SignedUpload{}, fail(ErrInvalidPath, d.name, "temporary_upload_url", clean, "visibility must be private or public", nil)
	}
	if po.Visibility == "" {
		po.Visibility = entry.visibility
	}
	if po.ContentType != "" {
		if _, _, err := mime.ParseMediaType(po.ContentType); err != nil {
			return SignedUpload{}, fail(ErrInvalidPath, d.name, "temporary_upload_url", clean, "invalid ContentType", err)
		}
	}
	if st.maxFileBytes > 0 && (po.MaxBytes <= 0 || po.MaxBytes > st.maxFileBytes) {
		po.MaxBytes = st.maxFileBytes
	}
	if s, ok := entry.store.(Signer); ok {
		return s.TemporaryUploadURL(ctx, clean, ttl, po)
	}
	signed, exp, err := st.signLocalURL(entry, grant{
		method: "PUT", disk: d.name, path: clean,
		contentType: po.ContentType, maxBytes: po.MaxBytes, vis: po.Visibility, types: normalizeAllowedTypes(po.AllowedTypes),
	}, ttl, st.now(ctx))
	if err != nil {
		return SignedUpload{}, err
	}
	var hdrs map[string]string
	if po.ContentType != "" {
		hdrs = map[string]string{"Content-Type": po.ContentType}
	}
	return SignedUpload{
		URL:       signed,
		Method:    "PUT",
		Headers:   hdrs,
		ExpiresAt: exp,
	}, nil
}
