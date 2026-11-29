package config

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/avesst/garner/internal/glob"
)

var (
	// Names used in URLs, file names and metric labels.
	reName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	// Client file prefix: becomes <name>.sources, <name>.repo, <name>.gpg.
	reClientName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	// Debian suite and rpm release names.
	reDistribution = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	reDebArch      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	reRPMArch      = regexp.MustCompile(`^[a-z0-9][a-z0-9_]*$`)
	// OCI repository names (distribution spec); the oci package applies
	// the same rule and also refuses reserved components.
	reImage = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	// Hosts in auth_hosts.
	reHost = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]+)?$`)
)

// reservedImageComponents may not appear in an image name (section 19).
var reservedImageComponents = []string{"blobs", "manifests", "tags", "uploads", "referrers"}

// problems collects validation messages, each prefixed with the key path.
type problems []string

func (p *problems) add(path, format string, args ...any) {
	*p = append(*p, path+": "+fmt.Sprintf(format, args...))
}

// Validate checks the configuration and reports every problem at once.
// It works offline: files referenced by *_file keys are not opened, so CI can
// validate a file whose secrets only exist in production.
func (c *Config) Validate() error {
	var p problems
	c.validateServer(&p)
	c.validateLogAndMetrics(&p)
	c.validateStorage(&p)
	for i, k := range c.Signing.Keys {
		if k.KeyFile == "" {
			p.add(fmt.Sprintf("signing.keys[%d].key_file", i), "is required")
		}
	}
	if c.Formats.Deb == nil && c.Formats.RPM == nil && c.Formats.OCI == nil {
		// About the whole file, so no key path.
		p = append(p, "no package format is configured; list one or more of deb, rpm and oci under formats")
	}
	if c.Formats.OCI != nil {
		if c.Formats.OCI.Retention < 0 {
			p.add("formats.oci.retention", "must not be negative, got %d", c.Formats.OCI.Retention)
		}
		if u := c.Formats.OCI.PublicURL; u != "" {
			if pu, err := url.Parse(u); err != nil ||
				(pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" || pu.User != nil ||
				(pu.Path != "" && pu.Path != "/") || pu.RawQuery != "" || pu.Fragment != "" {
				p.add("formats.oci.public_url", "must be an absolute http or https URL without credentials, path, query or fragment (clients find the registry at /v2/ on the host root), got %q", redactURL(u))
			}
		}
		if c.Formats.OCI.UploadExpiry < time.Minute {
			p.add("formats.oci.upload_expiry", "must be at least 1m, got %s", c.Formats.OCI.UploadExpiry)
		}
	}
	if c.Formats.Deb != nil {
		validateList(&p, "formats.deb.architectures", c.Formats.Deb.Architectures, reDebArch, "all")
		validateList(&p, "formats.deb.suites", c.Formats.Deb.Suites, reDistribution, "")
	}
	if c.Formats.RPM != nil {
		validateList(&p, "formats.rpm.architectures", c.Formats.RPM.Architectures, reRPMArch, "noarch")
		// No x86_64 or EL host runs i686: i686 packages are multilib, served
		// from the x86_64 repository.
		if slices.Contains(c.Formats.RPM.Architectures, "i686") && !slices.Contains(c.Formats.RPM.Architectures, "x86_64") {
			p.add("formats.rpm.architectures", "i686 packages are published in the x86_64 repository (multilib), so x86_64 must be listed too")
		}
		validateList(&p, "formats.rpm.releases", c.Formats.RPM.Releases, reDistribution, "")
	}
	validateSettings(&p, "defaults", Settings{Retention: c.Defaults.Retention,
		PollInterval: c.Defaults.PollInterval, Verify: c.Defaults.Verify,
		Approval: c.Defaults.Approval, MinReleaseAge: c.Defaults.MinReleaseAge})
	forges := c.validateForges(&p)
	registries := c.validateRegistries(&p)
	c.validateSources(&p, forges, registries)
	if len(p) > 0 {
		return &ValidationError{Problems: p}
	}
	return nil
}

func (c *Config) validateServer(p *problems) {
	s := c.Server
	validateListen(p, "server.listen", s.Listen, false)
	if s.PublicURL == "" {
		p.add("server.public_url", "is required")
	} else if u, err := url.Parse(s.PublicURL); err != nil ||
		(u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" {
		p.add("server.public_url", "must be an absolute http or https URL without credentials, query or fragment, got %q", redactURL(s.PublicURL))
	}
	if !reClientName.MatchString(s.ClientName) {
		p.add("server.client_name", "must match %s, got %q", reClientName, s.ClientName)
	}
	for i, tp := range s.TrustedProxies {
		if _, err := parseProxy(tp); err != nil {
			p.add(fmt.Sprintf("server.trusted_proxies[%d]", i), "must be an IP address or CIDR prefix, got %q", tp)
		}
	}
}

// TrustedProxyPrefixes returns server.trusted_proxies as prefixes. A bare
// address becomes a single-address prefix. Call it only on a validated
// configuration.
func (c *Config) TrustedProxyPrefixes() []netip.Prefix {
	out := make([]netip.Prefix, 0, len(c.Server.TrustedProxies))
	for _, s := range c.Server.TrustedProxies {
		if pfx, err := parseProxy(s); err == nil {
			out = append(out, pfx)
		}
	}
	return out
}

func parseProxy(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		pfx, err := netip.ParsePrefix(s)
		return pfx.Masked(), err
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

func validateListen(p *problems, path, addr string, emptyOK bool) {
	if addr == "" {
		if !emptyOK {
			p.add(path, "is required")
		}
		return
	}
	if _, port, err := net.SplitHostPort(addr); err != nil || port == "" {
		p.add(path, "must be host:port or :port, got %q", addr)
	}
}

func (c *Config) validateLogAndMetrics(p *problems) {
	validateListen(p, "metrics.listen", c.Metrics.Listen, true)
	if !slices.Contains([]string{"json", "text"}, c.Log.Format) {
		p.add("log.format", "must be json or text, got %q", c.Log.Format)
	}
	if !slices.Contains([]string{"debug", "info", "warn", "error"}, c.Log.Level) {
		p.add("log.level", "must be debug, info, warn or error, got %q", c.Log.Level)
	}
}

func (c *Config) validateStorage(p *problems) {
	if _, err := c.SQLitePath(); err != nil {
		p.add("database.url", "%v", err)
	}
	if !filepath.IsAbs(c.Storage.Path) {
		p.add("storage.path", "must be an absolute path, got %q", c.Storage.Path)
	}
	if c.Storage.GCGrace < 0 {
		p.add("storage.gc_grace", "must not be negative")
	}
	if c.Storage.IndexHistory < 0 {
		p.add("storage.index_history", "must not be negative")
	}
	if c.Storage.SnapshotRetention < 2 {
		p.add("storage.snapshot_retention", "must be at least 2, so the previous snapshot survives a publish")
	}
	if c.Storage.MaxPackageSize <= 0 {
		p.add("storage.max_package_size", "must be greater than zero")
	}
}

// SQLitePath returns the database file path from database.url.
func (c *Config) SQLitePath() (string, error) {
	u := c.Database.URL
	switch {
	case strings.HasPrefix(u, "postgres://"), strings.HasPrefix(u, "postgresql://"):
		return "", fmt.Errorf("PostgreSQL is not supported yet; use sqlite:///path/to/garner.db")
	case !strings.HasPrefix(u, "sqlite://"):
		return "", fmt.Errorf("must be sqlite:///absolute/path, got %q", u)
	}
	path := strings.TrimPrefix(u, "sqlite://")
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("must be sqlite:///absolute/path (three slashes), got %q", u)
	}
	return path, nil
}

// validateList checks a non-empty list of unique names. forbidden is a
// name with special meaning that may not be configured explicitly.
func validateList(p *problems, path string, items []string, re *regexp.Regexp, forbidden string) {
	if len(items) == 0 {
		p.add(path, "must list at least one entry")
	}
	seen := map[string]bool{}
	for i, it := range items {
		ip := fmt.Sprintf("%s[%d]", path, i)
		switch {
		case forbidden != "" && it == forbidden:
			p.add(ip, "%q is implicit and must not be listed", it)
		case !re.MatchString(it):
			p.add(ip, "must match %s, got %q", re, it)
		case seen[it]:
			p.add(ip, "%q is listed twice", it)
		}
		seen[it] = true
	}
}

func validateSettings(p *problems, path string, st Settings) {
	if st.Retention < 1 {
		p.add(path+".retention", "must be at least 1, got %d", st.Retention)
	}
	if st.PollInterval < time.Minute {
		p.add(path+".poll_interval", "must be at least 1m, got %s", st.PollInterval)
	}
	if st.Verify != "opportunistic" && st.Verify != "required" {
		p.add(path+".verify", "must be opportunistic or required, got %q", st.Verify)
	}
	if st.Approval != "auto" && st.Approval != "manual" {
		p.add(path+".approval", "must be auto or manual, got %q", st.Approval)
	}
	if st.MinReleaseAge < 0 {
		p.add(path+".min_release_age", "must not be negative, got %s", st.MinReleaseAge)
	}
}

// forgeTypes maps each accepted type to its canonical name; gitea is an
// alias of forgejo.
var forgeTypes = map[string]string{
	"github": "github", "forgejo": "forgejo", "gitea": "forgejo", "gitlab": "gitlab",
}

// validateForges checks the forges and returns their canonical types by name.
func (c *Config) validateForges(p *problems) map[string]string {
	types := map[string]string{}
	for i, f := range c.Forges {
		fp := fmt.Sprintf("forges[%d]", i)
		if !reName.MatchString(f.Name) {
			p.add(fp+".name", "must match %s, got %q", reName, f.Name)
		} else if _, dup := types[f.Name]; dup {
			p.add(fp+".name", "%q is used by another forge", f.Name)
		}
		typ, ok := forgeTypes[f.Type]
		if !ok {
			p.add(fp+".type", "must be github, forgejo, gitea or gitlab, got %q", f.Type)
		}
		types[f.Name] = typ
		switch {
		case f.URL == "" && typ != "github":
			p.add(fp+".url", "is required for type %s", f.Type)
		case f.URL != "":
			// Tokens are sent to this URL, so it must use TLS (design section 7).
			if u, err := url.Parse(f.URL); err != nil || u.Scheme != "https" || u.Host == "" {
				p.add(fp+".url", "must be an absolute https URL, got %q", f.URL)
			}
		}
		if f.TokenEnv != "" && f.TokenFile != "" {
			p.add(fp, "set token_env or token_file, not both")
		}
		if f.MaxConcurrent < 1 {
			p.add(fp+".max_concurrent", "must be at least 1, got %d", f.MaxConcurrent)
		}
		if f.Proxy != "" {
			if u, err := url.Parse(f.Proxy); err != nil || u.Host == "" ||
				!slices.Contains([]string{"http", "https", "socks5"}, u.Scheme) {
				p.add(fp+".proxy", "must be an http, https or socks5 URL, got %q", f.Proxy)
			}
		}
	}
	return types
}

// validateRegistries checks the registries and returns their names.
func (c *Config) validateRegistries(p *problems) map[string]bool {
	names := map[string]bool{}
	for i, r := range c.Registries {
		rp := fmt.Sprintf("registries[%d]", i)
		if !reName.MatchString(r.Name) {
			p.add(rp+".name", "must match %s, got %q", reName, r.Name)
		} else if names[r.Name] {
			p.add(rp+".name", "%q is used by another registry", r.Name)
		}
		names[r.Name] = true
		// Credentials are sent to this URL, so it must use TLS.
		if u, err := url.Parse(r.URL); err != nil || u.Scheme != "https" || u.Host == "" ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" {
			p.add(rp+".url", "must be an https URL without a path, got %q", r.URL)
		}
		if r.TokenEnv != "" && r.TokenFile != "" {
			p.add(rp, "set token_env or token_file, not both")
		}
		if r.Username != "" && r.TokenEnv == "" && r.TokenFile == "" {
			p.add(rp+".username", "needs token_env or token_file")
		}
		for j, h := range r.AuthHosts {
			if !reHost.MatchString(h) {
				p.add(fmt.Sprintf("%s.auth_hosts[%d]", rp, j), "must be a host name, optionally with a port, got %q", h)
			}
		}
		if r.MaxConcurrent < 1 {
			p.add(rp+".max_concurrent", "must be at least 1, got %d", r.MaxConcurrent)
		}
		if r.Proxy != "" {
			if u, err := url.Parse(r.Proxy); err != nil || u.Host == "" ||
				!slices.Contains([]string{"http", "https", "socks5"}, u.Scheme) {
				p.add(rp+".proxy", "must be an http, https or socks5 URL, got %q", r.Proxy)
			}
		}
	}
	return names
}

func (c *Config) validateSources(p *problems, forges map[string]string, registries map[string]bool) {
	names := map[string]bool{}
	images := map[string]string{} // local image name -> source
	for i, s := range c.Sources {
		sp := fmt.Sprintf("sources[%d]", i)
		if !reName.MatchString(s.Name) {
			p.add(sp+".name", "must match %s, got %q", reName, s.Name)
		} else if names[s.Name] {
			p.add(sp+".name", "%q is used by another source", s.Name)
		}
		names[s.Name] = true

		if s.Registry != "" || s.Forge == "" && (s.Image != "" || len(s.Tags) > 0) {
			c.validateRegistrySource(p, sp, s, registries)
			// Two sources delivering one name would hold every image of
			// the second as an ownership conflict.
			if other, dup := images[s.LocalName()]; dup && s.LocalName() != "" {
				p.add(sp, "serves its images as %q, as source %q does; set a different as", s.LocalName(), other)
			}
			images[s.LocalName()] = s.Name
			validateSettings(p, sp, c.Settings(s))
			continue
		}
		if s.Image != "" || len(s.Tags) > 0 || s.As != "" {
			p.add(sp, "image, tags and as only apply to registry sources")
		}
		typ, ok := forges[s.Forge]
		if !ok {
			p.add(sp+".forge", "unknown forge %q", s.Forge)
		}
		c.validateSourceTarget(p, sp, s, typ)
		validateGlobs(p, sp+".owns", s.Owns)
		validateGlobs(p, sp+".include", s.Include)
		validateGlobs(p, sp+".exclude", s.Exclude)
		validateGlobs(p, sp+".checksums", s.Checksums)
		c.validateAssets(p, sp, s.Assets)

		validateSettings(p, sp, c.Settings(s))
	}
	c.validateOwnership(p)
}

// validateRegistrySource checks a source that syncs images from a
// registry.
func (c *Config) validateRegistrySource(p *problems, sp string, s Source, registries map[string]bool) {
	if s.Forge != "" {
		p.add(sp, "set forge or registry, not both")
	}
	if !registries[s.Registry] {
		p.add(sp+".registry", "unknown registry %q", s.Registry)
	}
	if c.Formats.OCI == nil {
		p.add(sp+".registry", "registry sources need formats.oci")
	}
	if s.Repo != "" || s.Org != "" || s.Group != "" || len(s.Assets) > 0 || len(s.Include) > 0 ||
		len(s.Exclude) > 0 || len(s.Checksums) > 0 || s.Recursive != nil || s.Archived || s.Forks {
		p.add(sp, "repo, org, group, assets, include, exclude, checksums, recursive, archived and forks only apply to forge sources")
	}
	validateImageName(p, sp+".image", s.Image, true)
	validateImageName(p, sp+".as", s.As, false)
	if len(s.Tags) == 0 {
		p.add(sp+".tags", "must list at least one tag glob")
	}
	validateGlobs(p, sp+".tags", s.Tags)
	validateGlobs(p, sp+".owns", s.Owns)
}

func validateImageName(p *problems, path, name string, required bool) {
	if name == "" {
		if required {
			p.add(path, "is required")
		}
		return
	}
	if len(name) > 255 || !reImage.MatchString(name) {
		p.add(path, "must be an image name such as team/tool, got %q", name)
		return
	}
	for _, c := range strings.Split(name, "/") {
		if slices.Contains(reservedImageComponents, c) {
			p.add(path, "%q has the reserved component %q", name, c)
		}
	}
}

func (c *Config) validateSourceTarget(p *problems, sp string, s Source, typ string) {
	set := 0
	for _, v := range []string{s.Repo, s.Org, s.Group} {
		if v != "" {
			set++
		}
	}
	if set != 1 {
		p.add(sp, "set exactly one of repo, org or group")
		return
	}
	switch {
	case s.Repo != "":
		parts := strings.Split(s.Repo, "/")
		if len(parts) < 2 || slices.Contains(parts, "") {
			p.add(sp+".repo", "must be owner/name, got %q", s.Repo)
		}
		if len(s.Include) > 0 {
			p.add(sp+".include", "only applies to org and group sources")
		}
	case s.Org != "" && typ == "gitlab":
		p.add(sp+".org", "GitLab sources use group, not org")
	case s.Group != "" && typ != "" && typ != "gitlab":
		p.add(sp+".group", "only GitLab sources use group; use org")
	}
	if s.Recursive != nil && (s.Group == "" || typ != "gitlab") {
		p.add(sp+".recursive", "only applies to GitLab group sources")
	}
}

func validateGlobs(p *problems, path string, globs []string) {
	for i, g := range globs {
		if err := glob.Validate(g); err != nil {
			p.add(fmt.Sprintf("%s[%d]", path, i), "%v", err)
		}
	}
}

func (c *Config) validateAssets(p *problems, sp string, rules []AssetRule) {
	for j, r := range rules {
		rp := fmt.Sprintf("%s.assets[%d]", sp, j)
		if r.Match == "" {
			p.add(rp+".match", "is required")
		} else if err := glob.Validate(r.Match); err != nil {
			p.add(rp+".match", "%v", err)
		}
		if r.Suite == "" && r.Release == "" {
			p.add(rp, "set suite, release or both")
		}
		switch {
		case r.Suite == "":
		case c.Formats.Deb == nil:
			p.add(rp+".suite", "set, but formats.deb is not configured")
		case !slices.Contains(c.Formats.Deb.Suites, r.Suite):
			p.add(rp+".suite", "unknown suite %q (formats.deb.suites: %s)", r.Suite, strings.Join(c.Formats.Deb.Suites, ", "))
		}
		switch {
		case r.Release == "":
		case c.Formats.RPM == nil:
			p.add(rp+".release", "set, but formats.rpm is not configured")
		case !slices.Contains(c.Formats.RPM.Releases, r.Release):
			p.add(rp+".release", "unknown release %q (formats.rpm.releases: %s)", r.Release, strings.Join(c.Formats.RPM.Releases, ", "))
		}
	}
}

// validateOwnership rejects owns: globs of different sources that can match
// the same package name (design section 8). Forge and registry sources
// deliver formats of different namespaces, so only sources of one kind
// can collide (section 19).
func (c *Config) validateOwnership(p *problems) {
	for i := range c.Sources {
		for j := i + 1; j < len(c.Sources); j++ {
			a, b := c.Sources[i], c.Sources[j]
			if a.IsRegistry() != b.IsRegistry() {
				continue
			}
			for _, ga := range a.Owns {
				for _, gb := range b.Owns {
					ex, ok, err := glob.Overlap(ga, gb)
					if err != nil || !ok {
						continue // invalid globs are reported separately
					}
					p.add(fmt.Sprintf("sources[%d].owns", j),
						"%q overlaps %q in source %q; both match %q",
						gb, ga, a.Name, ex)
				}
			}
		}
	}
}

// redactURL hides a password in raw, so that a validation error does not
// log it.
func redactURL(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Redacted()
	}
	return raw
}
