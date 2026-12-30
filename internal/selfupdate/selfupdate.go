// Package selfupdate implements verified, atomic binary self-updates using
// only the Go standard library.
//
// By default it fetches releases from GitHub Releases of DTT-JP/mcphub
// (https://api.github.com/repos/DTT-JP/mcphub/releases/latest). A custom
// manifest JSON URL over HTTPS is also supported.
package selfupdate

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultRepo is the canonical GitHub repository for MCPHub releases.
	DefaultRepo = "DTT-JP/mcphub"
	// DefaultPubKey is the optional pinned Ed25519 release signing public key (64 hex chars).
	// Generate a pair with `go run ./cmd/hubsign -genkey`, store PRIVATE_KEY_HEX in GitHub Secrets
	// MCPHUB_RELEASE_SIGNING_KEY, and paste PUBLIC_KEY_HEX here.
	DefaultPubKey = "5b19f10b08534ffc9c626b76e1f9984077efb5ae5e5538cca20dfd44f8594354"
	// MaxAssetSize caps downloaded binary payloads at 100 MiB.
	MaxAssetSize int64 = 100 << 20
	// MaxManifestSize caps manifest / release JSON payloads at 2 MiB.
	MaxManifestSize int64 = 2 << 20
	// maxRedirects caps HTTP redirects followed during update fetches.
	maxRedirects = 5
)

var repoNameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// Asset describes a platform-specific release binary.
type Asset struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Sig    string `json:"sig,omitempty"` // optional hex-encoded Ed25519 signature of raw binary bytes
}

// Manifest describes a release published for self-update.
type Manifest struct {
	Version string           `json:"version"`
	Notes   string           `json:"notes,omitempty"`
	Assets  map[string]Asset `json:"assets"` // key: "<goos>/<goarch>"
}

// CheckResult summarizes the outcome of a version check.
type CheckResult struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	Notes           string `json:"notes,omitempty"`
	Platform        string `json:"platform"`
	Source          string `json:"source"`
	AssetName       string `json:"asset_name,omitempty"`
	AssetURL        string `json:"asset_url,omitempty"`
	SHA256          string `json:"sha256,omitempty"`
	HasSignature    bool   `json:"has_signature"`
}

// Options configures HTTP fetching and verification behavior.
type Options struct {
	Context        context.Context
	HTTPClient     *http.Client
	AllowLoopback  bool   // permit plain http:// for 127.0.0.1 / ::1 / localhost (tests only)
	AllowPre       bool   // permit GitHub prerelease entries (defaults to false)
	ExpectedPubKey string // optional hex-encoded Ed25519 public key
	GOOS           string
	GOARCH         string
	// GitHubAPIBase overrides https://api.github.com (tests point it at an
	// httptest server serving /repos/<repo>/releases arrays). Empty = default.
	GitHubAPIBase string
}

// githubAPIBase returns the API base URL without a trailing slash.
func (o Options) githubAPIBase() string {
	b := strings.TrimRight(strings.TrimSpace(o.GitHubAPIBase), "/")
	if b == "" {
		return "https://api.github.com"
	}
	return b
}

func (o Options) ctx() context.Context {
	if o.Context != nil {
		return o.Context
	}
	return context.Background()
}

func (o Options) client() *http.Client {
	var c http.Client
	if o.HTTPClient != nil {
		// Shallow-copy so we never mutate the caller's client and always enforce redirect guards.
		c = *o.HTTPClient
	} else {
		c.Timeout = 2 * time.Minute
	}
	prevRedirect := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return errors.New("selfupdate: too many redirects")
		}
		if err := validateURL(req.URL.String(), o.AllowLoopback); err != nil {
			return err
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		return nil
	}
	return &c
}

func (o Options) platform() string {
	osName := o.GOOS
	if osName == "" {
		osName = runtime.GOOS
	}
	arch := o.GOARCH
	if arch == "" {
		arch = runtime.GOARCH
	}
	return osName + "/" + arch
}

func validateURL(raw string, allowLoopback bool) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("selfupdate: invalid URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		if u.Host == "" {
			return errors.New("selfupdate: URL missing host")
		}
		return nil
	case "http":
		if allowLoopback && isLoopbackHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("selfupdate: plain HTTP is rejected (HTTPS required): %s", raw)
	default:
		return fmt.Errorf("selfupdate: unsupported URL scheme %q (HTTPS required)", u.Scheme)
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// CompareVersions compares two SemVer 2.0.0-like version strings (leading "v" allowed).
// Returns -1 if a < b, 0 if a == b, 1 if a > b.
func CompareVersions(a, b string) int {
	pa := parseVersionParts(a)
	pb := parseVersionParts(b)
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(pa) {
			va = pa[i]
		}
		if i < len(pb) {
			vb = pb[i]
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return comparePreRelease(preReleaseSuffix(a), preReleaseSuffix(b))
}

func comparePreRelease(sa, sb string) int {
	if sa == sb {
		return 0
	}
	if sa == "" {
		return 1 // release > pre-release
	}
	if sb == "" {
		return -1
	}
	aParts := strings.Split(sa, ".")
	bParts := strings.Split(sb, ".")
	n := len(aParts)
	if len(bParts) < n {
		n = len(bParts)
	}
	for i := 0; i < n; i++ {
		ai, aNum := strconv.Atoi(aParts[i])
		bi, bNum := strconv.Atoi(bParts[i])
		switch {
		case aNum == nil && bNum == nil:
			if ai < bi {
				return -1
			}
			if ai > bi {
				return 1
			}
		case aNum == nil && bNum != nil:
			return -1 // numeric < non-numeric per SemVer 2.0.0
		case aNum != nil && bNum == nil:
			return 1
		default:
			if aParts[i] < bParts[i] {
				return -1
			}
			if aParts[i] > bParts[i] {
				return 1
			}
		}
	}
	if len(aParts) < len(bParts) {
		return -1
	}
	if len(aParts) > len(bParts) {
		return 1
	}
	return 0
}

func parseVersionParts(v string) []int {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	if v == "" {
		return nil
	}
	raw := strings.Split(v, ".")
	parts := make([]int, 0, len(raw))
	for _, r := range raw {
		n, err := strconv.Atoi(r)
		if err != nil {
			n = 0
		}
		parts = append(parts, n)
	}
	return parts
}

func preReleaseSuffix(v string) string {
	v = strings.TrimSpace(v)
	if idx := strings.IndexByte(v, '+'); idx >= 0 {
		v = v[:idx]
	}
	if idx := strings.IndexByte(v, '-'); idx >= 0 {
		return v[idx+1:]
	}
	return ""
}

func doGet(rawURL string, opts Options, accept string) (*http.Response, error) {
	if err := validateURL(rawURL, opts.AllowLoopback); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(opts.ctx(), http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("selfupdate: build request: %w", err)
	}
	req.Header.Set("User-Agent", "mcphub-selfupdate/0.2.1")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	return opts.client().Do(req)
}

func httpStatusError(prefix string, resp *http.Response) error {
	if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0") {
		retry := strings.TrimSpace(resp.Header.Get("Retry-After"))
		if retry != "" {
			return fmt.Errorf("%s: rate limited (HTTP %d, retry after %ss)", prefix, resp.StatusCode, retry)
		}
		return fmt.Errorf("%s: rate limited (HTTP %d)", prefix, resp.StatusCode)
	}
	return fmt.Errorf("%s: HTTP %d", prefix, resp.StatusCode)
}

// FetchManifest fetches and parses a release manifest JSON over HTTPS.
func FetchManifest(manifestURL string, opts Options) (*Manifest, error) {
	resp, err := doGet(manifestURL, opts, "application/json")
	if err != nil {
		return nil, fmt.Errorf("selfupdate: fetch manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, httpStatusError("selfupdate: manifest", resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxManifestSize+1))
	if err != nil {
		return nil, fmt.Errorf("selfupdate: read manifest: %w", err)
	}
	if int64(len(body)) > MaxManifestSize {
		return nil, errors.New("selfupdate: manifest exceeds size limit")
	}
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("selfupdate: parse manifest: %w", err)
	}
	if strings.TrimSpace(m.Version) == "" {
		return nil, errors.New("selfupdate: manifest missing version")
	}
	return &m, nil
}

// GitHubRelease is the subset of the GitHub Releases API response we use.
type GitHubRelease struct {
	TagName    string `json:"tag_name"`
	Body       string `json:"body"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		Digest             string `json:"digest"` // e.g. "sha256:<64 hex>"
	} `json:"assets"`
}

func parseChecksums(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(strings.TrimSpace(fields[0]))
		if len(sum) != 64 {
			continue
		}
		if _, err := hex.DecodeString(sum); err != nil {
			continue
		}
		name := strings.TrimPrefix(fields[len(fields)-1], "*")
		name = filepath.Base(name)
		out[strings.ToLower(name)] = sum
	}
	return out
}

// expectedExactAssetName matches the exact filenames published by .github/workflows/ci.yml
// (mcphub, hubctl, hubctl.exe, mcphub-agent.exe).
func expectedExactAssetName(component, goos string) string {
	comp := strings.ToLower(strings.TrimSpace(component))
	if strings.EqualFold(goos, "windows") {
		return comp + ".exe"
	}
	return comp
}

// matchAssetName returns (matched, exact).
// It supports both the exact CI filenames (e.g. mcphub-agent.exe) and
// <component>-<goos>-<goarch>[.exe] variants without prefix collisions.
func matchAssetName(assetName, component, goos, goarch string) (bool, bool) {
	n := strings.ToLower(strings.TrimSpace(assetName))
	comp := strings.ToLower(strings.TrimSpace(component))
	osLow := strings.ToLower(strings.TrimSpace(goos))
	archLow := strings.ToLower(strings.TrimSpace(goarch))

	if strings.HasSuffix(n, ".sha256") || strings.HasSuffix(n, ".sig") || strings.HasSuffix(n, ".txt") || strings.HasSuffix(n, ".json") {
		return false, false
	}
	// Never treat installer bundles as self-update binary targets.
	if strings.Contains(n, "-setup") || strings.Contains(n, "_setup") {
		return false, false
	}
	// Exact match (matches .github/workflows/ci.yml output).
	if n == expectedExactAssetName(comp, osLow) {
		return true, true
	}
	// Prevent "mcphub" from matching "mcphub-agent-..."
	if comp == "mcphub" && (strings.HasPrefix(n, "mcphub-agent") || strings.HasPrefix(n, "mcphub_agent")) {
		return false, false
	}
	// Platform-suffixed form: <component>-<goos>-<goarch>[.exe] or <component>_<goos>_<goarch>[.exe]
	if !strings.HasPrefix(n, comp+"-") && !strings.HasPrefix(n, comp+"_") {
		return false, false
	}
	stem := strings.TrimSuffix(n, ".exe")
	tokens := strings.FieldsFunc(stem, func(r rune) bool { return r == '-' || r == '_' })
	hasOS, hasArch := false, false
	for _, tok := range tokens {
		if tok == osLow {
			hasOS = true
		}
		if tok == archLow {
			hasArch = true
		}
	}
	if !hasOS || !hasArch {
		return false, false
	}
	if osLow == "windows" && !strings.HasSuffix(n, ".exe") {
		return false, false
	}
	if osLow != "windows" && strings.HasSuffix(n, ".exe") {
		return false, false
	}
	return true, false
}

// CheckGitHubRelease checks the latest GitHub Release of repo (defaults to DTT-JP/mcphub)
// for component ("mcphub", "hubctl", or "mcphub-agent") and builds a verified Manifest.
func CheckGitHubRelease(repo, component, currentVersion string, opts ...Options) (*CheckResult, *Manifest, error) {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if strings.TrimSpace(repo) == "" {
		repo = DefaultRepo
	}
	repo = strings.Trim(strings.TrimSpace(repo), "/")
	if !repoNameRE.MatchString(repo) {
		return nil, nil, fmt.Errorf("selfupdate: invalid GitHub repository name: %q", repo)
	}
	apiURL := o.githubAPIBase() + "/repos/" + repo + "/releases/latest"
	return CheckGitHubReleaseURL(apiURL, component, currentVersion, o)
}

// CheckGitHubReleaseURL fetches a GitHub Releases API JSON endpoint and matches
// the asset for component and current platform.
func CheckGitHubReleaseURL(apiURL, component, currentVersion string, opts Options) (*CheckResult, *Manifest, error) {
	resp, err := doGet(apiURL, opts, "application/vnd.github+json")
	if err != nil {
		return nil, nil, fmt.Errorf("selfupdate: fetch github release: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, httpStatusError("selfupdate: github release", resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxManifestSize+1))
	if err != nil {
		return nil, nil, fmt.Errorf("selfupdate: read github release: %w", err)
	}
	if int64(len(body)) > MaxManifestSize {
		return nil, nil, errors.New("selfupdate: github release response exceeds size limit")
	}
	var rel GitHubRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, nil, fmt.Errorf("selfupdate: parse github release: %w", err)
	}
	if rel.Draft {
		return nil, nil, errors.New("selfupdate: refusing draft release")
	}
	if rel.Prerelease && !opts.AllowPre {
		return nil, nil, errors.New("selfupdate: refusing prerelease")
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return nil, nil, errors.New("selfupdate: github release missing tag_name")
	}
	return buildGitHubReleaseResult(apiURL, rel, component, currentVersion, opts)
}

// SuzumeTagMarker identifies the Suzume Pre-Release channel (v*-Suzume.*).
const SuzumeTagMarker = "-Suzume."

// maxReleasesListSize caps GET /releases?per_page=30 payloads (release notes
// make these larger than a single release).
const maxReleasesListSize int64 = 8 << 20

// CheckGitHubReleases checks the Suzume release channel of repo
// (/releases?per_page=30): non-draft releases whose tag contains "-Suzume."
// (prerelease allowed, as CI publishes them with prerelease: true), then picks
// the highest version by CompareVersions. Used for components whose releases
// are only published on the Suzume channel (sagent, shubctl, smcphub).
func CheckGitHubReleases(repo, component, currentVersion string, opts ...Options) (*CheckResult, *Manifest, error) {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if strings.TrimSpace(repo) == "" {
		repo = DefaultRepo
	}
	repo = strings.Trim(strings.TrimSpace(repo), "/")
	if !repoNameRE.MatchString(repo) {
		return nil, nil, fmt.Errorf("selfupdate: invalid GitHub repository name: %q", repo)
	}
	apiURL := o.githubAPIBase() + "/repos/" + repo + "/releases?per_page=30"
	return checkGitHubReleasesURL(apiURL, component, currentVersion, o)
}

// CheckGitHubReleasesURL is CheckGitHubReleases against an explicit releases
// list URL (e.g. an httptest server in tests). The endpoint must return a
// GitHub Releases API array; non-draft v*-Suzume.* entries are considered and
// the highest version is picked. Used by shubctl/smcphub update tests to
// simulate Pre-Release releases with .sig assets.
func CheckGitHubReleasesURL(apiURL, component, currentVersion string, opts ...Options) (*CheckResult, *Manifest, error) {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	return checkGitHubReleasesURL(apiURL, component, currentVersion, o)
}

func checkGitHubReleasesURL(apiURL, component, currentVersion string, opts Options) (*CheckResult, *Manifest, error) {
	resp, err := doGet(apiURL, opts, "application/vnd.github+json")
	if err != nil {
		return nil, nil, fmt.Errorf("selfupdate: fetch github releases: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, httpStatusError("selfupdate: github releases", resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReleasesListSize+1))
	if err != nil {
		return nil, nil, fmt.Errorf("selfupdate: read github releases: %w", err)
	}
	if int64(len(body)) > maxReleasesListSize {
		return nil, nil, errors.New("selfupdate: github releases response exceeds size limit")
	}
	var rels []GitHubRelease
	if err := json.Unmarshal(body, &rels); err != nil {
		return nil, nil, fmt.Errorf("selfupdate: parse github releases: %w", err)
	}
	best := -1
	for i := range rels {
		r := rels[i]
		if r.Draft || strings.TrimSpace(r.TagName) == "" {
			continue
		}
		if !strings.Contains(r.TagName, SuzumeTagMarker) {
			continue
		}
		if best < 0 || CompareVersions(rels[best].TagName, r.TagName) < 0 {
			best = i
		}
	}
	if best < 0 {
		return nil, nil, errors.New("selfupdate: no Suzume release (v*-Suzume.*) found")
	}
	return buildGitHubReleaseResult(apiURL, rels[best], component, currentVersion, opts)
}

// buildGitHubReleaseResult matches the component asset for the current
// platform in one release and builds the verified Manifest.
func buildGitHubReleaseResult(apiURL string, rel GitHubRelease, component, currentVersion string, opts Options) (*CheckResult, *Manifest, error) {
	plat := opts.platform()
	goos, goarch, _ := strings.Cut(plat, "/")
	var matchedURL, matchedName, matchedSum, checksumsURL, sigURL string
	matchedExact := false

	for _, a := range rel.Assets {
		low := strings.ToLower(strings.TrimSpace(a.Name))
		if low == "checksums.txt" || low == "sha256sums" || low == "sha256sums.txt" {
			checksumsURL = a.BrowserDownloadURL
			continue
		}
		ok, exact := matchAssetName(a.Name, component, goos, goarch)
		if !ok {
			continue
		}
		if matchedExact && !exact {
			continue
		}
		if exact || matchedURL == "" {
			matchedName = a.Name
			matchedURL = a.BrowserDownloadURL
			matchedExact = exact
			matchedSum = ""
			d := strings.ToLower(strings.TrimSpace(a.Digest))
			if strings.HasPrefix(d, "sha256:") {
				matchedSum = strings.TrimPrefix(d, "sha256:")
			}
		}
	}

	if matchedURL != "" {
		for _, a := range rel.Assets {
			if strings.EqualFold(a.Name, matchedName+".sig") {
				sigURL = a.BrowserDownloadURL
				break
			}
		}
		if matchedSum == "" && checksumsURL != "" {
			cResp, err := doGet(checksumsURL, opts, "text/plain")
			if err != nil {
				return nil, nil, fmt.Errorf("selfupdate: fetch checksums: %w", err)
			}
			defer cResp.Body.Close()
			if cResp.StatusCode != http.StatusOK {
				return nil, nil, httpStatusError("selfupdate: checksums", cResp)
			}
			cb, err := io.ReadAll(io.LimitReader(cResp.Body, MaxManifestSize+1))
			if err != nil {
				return nil, nil, fmt.Errorf("selfupdate: read checksums: %w", err)
			}
			if int64(len(cb)) > MaxManifestSize {
				return nil, nil, errors.New("selfupdate: checksums file exceeds size limit")
			}
			sums := parseChecksums(string(cb))
			matchedSum = sums[strings.ToLower(matchedName)]
		}
	}

	var sigHex string
	if sigURL != "" {
		sResp, err := doGet(sigURL, opts, "text/plain")
		if err != nil {
			return nil, nil, fmt.Errorf("selfupdate: fetch signature: %w", err)
		}
		defer sResp.Body.Close()
		if sResp.StatusCode != http.StatusOK {
			return nil, nil, httpStatusError("selfupdate: signature", sResp)
		}
		sb, err := io.ReadAll(io.LimitReader(sResp.Body, 4096))
		if err != nil {
			return nil, nil, fmt.Errorf("selfupdate: read signature: %w", err)
		}
		sigHex = strings.TrimSpace(string(sb))
	}

	m := &Manifest{
		Version: rel.TagName,
		Notes:   strings.TrimSpace(rel.Body),
		Assets:  map[string]Asset{},
	}
	if matchedURL != "" {
		m.Assets[plat] = Asset{URL: matchedURL, SHA256: matchedSum, Sig: sigHex}
	}
	res := &CheckResult{
		CurrentVersion:  currentVersion,
		LatestVersion:   rel.TagName,
		UpdateAvailable: CompareVersions(currentVersion, rel.TagName) < 0,
		Notes:           m.Notes,
		Platform:        plat,
		Source:          apiURL,
		AssetName:       matchedName,
		AssetURL:        matchedURL,
		SHA256:          matchedSum,
		HasSignature:    sigHex != "",
	}
	return res, m, nil
}

// CheckAuto checks manifestURL if non-empty, otherwise checks GitHub Releases
// of DTT-JP/mcphub for the given component. Suzume-channel components (sagent,
// shubctl, smcphub) are only published as v*-Suzume.* Pre-Releases, so they
// are matched from the releases list; "mcphub" and other legacy components
// keep using /releases/latest (stable releases only).
func CheckAuto(manifestURL, component, currentVersion string, opts ...Options) (*CheckResult, *Manifest, error) {
	if strings.TrimSpace(manifestURL) != "" {
		return Check(manifestURL, currentVersion, opts...)
	}
	if isSuzumeChannelComponent(component) {
		return CheckGitHubReleases(DefaultRepo, component, currentVersion, opts...)
	}
	return CheckGitHubRelease(DefaultRepo, component, currentVersion, opts...)
}

// isSuzumeChannelComponent reports whether the component is published only on
// the Suzume Pre-Release channel (v*-Suzume.*).
func isSuzumeChannelComponent(component string) bool {
	switch strings.ToLower(strings.TrimSpace(component)) {
	case "sagent", "shubctl", "smcphub":
		return true
	}
	return false
}

// Check fetches the manifest and compares it against currentVersion.
func Check(manifestURL, currentVersion string, opts ...Options) (*CheckResult, *Manifest, error) {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	m, err := FetchManifest(manifestURL, o)
	if err != nil {
		return nil, nil, err
	}
	plat := o.platform()
	res := &CheckResult{
		CurrentVersion:  currentVersion,
		LatestVersion:   m.Version,
		UpdateAvailable: CompareVersions(currentVersion, m.Version) < 0,
		Notes:           m.Notes,
		Platform:        plat,
		Source:          manifestURL,
	}
	if a, ok := m.Assets[plat]; ok {
		res.AssetURL = a.URL
		res.SHA256 = a.SHA256
		res.HasSignature = strings.TrimSpace(a.Sig) != ""
	}
	return res, m, nil
}

// ApplyManifest applies an already-fetched manifest to the running executable,
// avoiding a second manifest fetch (TOCTOU fix).
func ApplyManifest(m *Manifest, currentVersion, expectedPubKeyHex string, opts ...Options) error {
	if m == nil {
		return errors.New("selfupdate: manifest is nil")
	}
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if expectedPubKeyHex != "" {
		o.ExpectedPubKey = expectedPubKeyHex
	}
	if CompareVersions(currentVersion, m.Version) >= 0 {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("selfupdate: resolve executable: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return fmt.Errorf("selfupdate: resolve executable symlink: %w", err)
	}
	return ApplyToPath(m, resolved, o)
}

// Apply downloads, verifies (SHA-256 required, Ed25519 optional), and atomically
// replaces the currently running executable with the latest release asset.
func Apply(manifestURL, currentVersion, expectedPubKeyHex string, opts ...Options) (*CheckResult, error) {
	res, m, err := Check(manifestURL, currentVersion, opts...)
	if err != nil {
		return nil, err
	}
	if !res.UpdateAvailable {
		return res, nil
	}
	if err := ApplyManifest(m, currentVersion, expectedPubKeyHex, opts...); err != nil {
		return nil, err
	}
	return res, nil
}

// ApplyToPath streams, verifies (SHA-256 required, Ed25519 optional), and
// atomically replaces targetPath with the asset for the configured platform.
func ApplyToPath(m *Manifest, targetPath string, opts Options) error {
	if m == nil {
		return errors.New("selfupdate: manifest is nil")
	}
	plat := opts.platform()
	asset, ok := m.Assets[plat]
	if !ok {
		return fmt.Errorf("selfupdate: no asset for platform %s in release %s", plat, m.Version)
	}
	if err := validateURL(asset.URL, opts.AllowLoopback); err != nil {
		return err
	}
	wantSumHex := strings.ToLower(strings.TrimSpace(asset.SHA256))
	if len(wantSumHex) != 64 {
		return errors.New("selfupdate: asset sha256 is required (64 hex chars)")
	}
	wantSum, err := hex.DecodeString(wantSumHex)
	if err != nil {
		return fmt.Errorf("selfupdate: invalid asset sha256 hex: %w", err)
	}

	var pubKey ed25519.PublicKey
	var sigBytes []byte
	pubHex := strings.TrimSpace(opts.ExpectedPubKey)
	if pubHex != "" {
		pubBytes, err := hex.DecodeString(pubHex)
		if err != nil || len(pubBytes) != ed25519.PublicKeySize {
			return errors.New("selfupdate: invalid Ed25519 public key hex")
		}
		sigHex := strings.TrimSpace(asset.Sig)
		if sigHex == "" {
			return errors.New("selfupdate: asset signature required when public key is set")
		}
		sigBytes, err = hex.DecodeString(sigHex)
		if err != nil || len(sigBytes) != ed25519.SignatureSize {
			return errors.New("selfupdate: invalid asset Ed25519 signature hex")
		}
		pubKey = ed25519.PublicKey(pubBytes)
	}

	resp, err := doGet(asset.URL, opts, "application/octet-stream")
	if err != nil {
		return fmt.Errorf("selfupdate: download asset: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return httpStatusError("selfupdate: asset", resp)
	}

	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".mcphub-update-*")
	if err != nil {
		return fmt.Errorf("selfupdate: create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(resp.Body, MaxAssetSize+1))
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("selfupdate: stream asset: %w", err)
	}
	if written == 0 {
		_ = tmp.Close()
		return errors.New("selfupdate: downloaded asset is empty")
	}
	if written > MaxAssetSize {
		_ = tmp.Close()
		return fmt.Errorf("selfupdate: asset exceeds %d bytes limit", MaxAssetSize)
	}

	gotSum := hasher.Sum(nil)
	if subtle.ConstantTimeCompare(gotSum, wantSum) != 1 {
		_ = tmp.Close()
		return fmt.Errorf("selfupdate: sha256 mismatch (want %s, got %s)", wantSumHex, hex.EncodeToString(gotSum))
	}

	if pubKey != nil {
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("selfupdate: seek temp file for signature verification: %w", err)
		}
		data, err := io.ReadAll(io.LimitReader(tmp, MaxAssetSize+1))
		if err != nil {
			_ = tmp.Close()
			return fmt.Errorf("selfupdate: read temp file for signature verification: %w", err)
		}
		if !ed25519.Verify(pubKey, data, sigBytes) {
			_ = tmp.Close()
			return errors.New("selfupdate: Ed25519 signature verification failed")
		}
	}

	mode := os.FileMode(0o755)
	if fi, err := os.Stat(targetPath); err == nil {
		mode = fi.Mode().Perm()
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("selfupdate: chmod temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("selfupdate: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("selfupdate: close temp file: %w", err)
	}

	if err := replaceAtomicFile(targetPath, tmpPath); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}

func replaceAtomicFile(targetPath, tmpPath string) error {
	if runtime.GOOS != "windows" {
		// On POSIX systems, rename over an existing path is atomic.
		if err := os.Rename(tmpPath, targetPath); err != nil {
			return fmt.Errorf("selfupdate: install new binary: %w", err)
		}
		return nil
	}
	// On Windows, a running executable cannot be overwritten directly, so rename it
	// to a unique backup path first, then move the new binary into place.
	bakPath := fmt.Sprintf("%s.%d.bak", targetPath, time.Now().UnixNano())
	err := os.Rename(targetPath, bakPath)
	hadExisting := true
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			hadExisting = false
		} else {
			return fmt.Errorf("selfupdate: backup existing binary: %w", err)
		}
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		if hadExisting {
			if rbErr := os.Rename(bakPath, targetPath); rbErr != nil {
				return fmt.Errorf("selfupdate: install failed (%v) and rollback failed (%v)", err, rbErr)
			}
		}
		return fmt.Errorf("selfupdate: install new binary: %w", err)
	}
	return nil
}
