package snp

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// ProtocolVersion is the wire version advertised in Node-Protocol and discovery.
	ProtocolVersion = "0.2"
	// ProtocolMajor is the URL base-path major (/node/v0).
	ProtocolMajor = "0"
	// BasePath is the versioned base path for this release.
	BasePath = "/node/v0"
	// SigAlg is the only signature algorithm in v0.2.
	SigAlg = "ecdsa-p256-sha256"
	// SigTag is the RFC 9421 tag parameter.
	SigTag = "suzume-node"
	// WireHeader is the protocol version header name.
	WireHeader = "Node-Protocol"
)

// Component is one covered component of a signature base, e.g.
// ID = `"@method"` or `"content-digest"` or `"signature";req;key="sig1"`.
type Component struct {
	ID    string
	Value string
}

// ContentDigest returns the RFC 9530 Content-Digest value for body.
func ContentDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
}

// CheckContentDigest compares a Content-Digest header value against body.
func CheckContentDigest(header string, body []byte) bool {
	want := ContentDigest(body)
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(header)), []byte(want)) == 1
}

// RequestComponents collects the SNP request covered components that are
// present, in the canonical order of SPEC §4.
func RequestComponents(r *RequestLike, body []byte) []Component {
	var cs []Component
	cs = append(cs, Component{`"@method"`, r.Method})
	cs = append(cs, Component{`"@authority"`, strings.ToLower(r.Authority)})
	cs = append(cs, Component{`"@path"`, r.Path})
	if r.Query != "" {
		cs = append(cs, Component{`"@query"`, "?" + r.Query})
	}
	add := func(name string) {
		if v, ok := r.Headers[name]; ok && v != "" {
			cs = append(cs, Component{`"` + name + `"`, strings.TrimSpace(v)})
		}
	}
	for _, h := range []string{"content-digest", "content-type", "content-range", "node-range", "range", "node-protocol", "node-e2ee", "node-frame-seq", "node-frame-meta"} {
		add(h)
	}
	return cs
}

// ResponseComponents collects the SNP response covered components.
func ResponseComponents(status int, headers map[string]string, reqSigRaw []byte, reqSigLabel string) []Component {
	var cs []Component
	cs = append(cs, Component{`"@status"`, strconv.Itoa(status)})
	add := func(name string) {
		if v, ok := headers[name]; ok && v != "" {
			cs = append(cs, Component{`"` + name + `"`, strings.TrimSpace(v)})
		}
	}
	for _, h := range []string{"content-digest", "content-type", "content-range", "retry-after", "location", "node-protocol", "node-e2ee", "node-range", "node-offset"} {
		add(h)
	}
	if len(reqSigRaw) > 0 {
		if reqSigLabel == "" {
			reqSigLabel = "sig1"
		}
		cs = append(cs, Component{
			ID:    `"signature";req;key="` + reqSigLabel + `"`,
			Value: ":" + base64.StdEncoding.EncodeToString(reqSigRaw) + ":",
		})
	}
	return cs
}

// SignatureBase builds the RFC 9421 signature base string and the
// @signature-params line.
func SignatureBase(comps []Component, created int64, nonce, keyid string) (base string, params string) {
	var sb strings.Builder
	ids := make([]string, 0, len(comps))
	for _, c := range comps {
		ids = append(ids, c.ID)
		sb.WriteString(c.ID)
		sb.WriteString(": ")
		sb.WriteString(c.Value)
		sb.WriteByte('\n')
	}
	params = "(" + strings.Join(ids, " ") + ")" +
		";created=" + strconv.FormatInt(created, 10) +
		";nonce=\"" + nonce + "\"" +
		";keyid=\"" + keyid + "\"" +
		";alg=\"" + SigAlg + "\"" +
		";tag=\"" + SigTag + "\""
	sb.WriteString(`"@signature-params": `)
	sb.WriteString(params)
	return sb.String(), params
}

// SignComponents signs the covered components with key and returns the
// Signature-Input entry (`label=(...);...`) and Signature entry (`label=:...:`).
func SignComponents(key *Key, label string, comps []Component, created int64, nonce string) (inputEntry, sigEntry string, rawSig []byte, err error) {
	if label == "" {
		label = "sig1"
	}
	if nonce == "" {
		nonce, err = RandomB64(24)
		if err != nil {
			return "", "", nil, err
		}
	}
	base, params := SignatureBase(comps, created, nonce, key.KeyID)
	rawSig, err = key.SignRaw([]byte(base))
	if err != nil {
		return "", "", nil, err
	}
	inputEntry = label + "=" + params
	sigEntry = label + "=:" + base64.StdEncoding.EncodeToString(rawSig) + ":"
	return inputEntry, sigEntry, rawSig, nil
}

// ParsedSig is one parsed entry of Signature-Input plus its Signature bytes.
type ParsedSig struct {
	Label      string
	Components []string
	Created    int64
	Nonce      string
	KeyID      string
	Alg        string
	Tag        string
	ParamsLine string // "(...);created=...;..."
	Raw        []byte
}

// ParseSignatureHeaders parses Signature-Input and Signature headers (which may
// each hold several comma-separated entries) and pairs entries by label.
func ParseSignatureHeaders(inputHeaders, sigHeaders []string) ([]ParsedSig, error) {
	inputs := splitHeaderEntries(strings.Join(inputHeaders, ","))
	sigs := map[string][]byte{}
	for _, ent := range splitHeaderEntries(strings.Join(sigHeaders, ",")) {
		lab, val, ok := strings.Cut(strings.TrimSpace(ent), "=")
		if !ok {
			return nil, fmt.Errorf("snp: malformed Signature entry")
		}
		val = strings.TrimSpace(val)
		if len(val) < 2 || val[0] != ':' || val[len(val)-1] != ':' {
			return nil, fmt.Errorf("snp: Signature must be a byte sequence")
		}
		raw, err := base64.StdEncoding.DecodeString(val[1 : len(val)-1])
		if err != nil {
			return nil, fmt.Errorf("snp: Signature base64 invalid")
		}
		sigs[strings.TrimSpace(lab)] = raw
	}
	var out []ParsedSig
	for _, ent := range inputs {
		ent = strings.TrimSpace(ent)
		if ent == "" {
			continue
		}
		lab, rest, ok := strings.Cut(ent, "=")
		if !ok {
			return nil, fmt.Errorf("snp: malformed Signature-Input")
		}
		ps, err := parseSigParams(rest)
		if err != nil {
			return nil, err
		}
		ps.Label = strings.TrimSpace(lab)
		raw, ok := sigs[ps.Label]
		if !ok {
			return nil, fmt.Errorf("snp: missing Signature for %s", ps.Label)
		}
		ps.Raw = raw
		out = append(out, ps)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("snp: no signature entries")
	}
	return out, nil
}

// parseSigParams parses `("a" "b";p=1);created=1;nonce="x"...`.
func parseSigParams(s string) (ParsedSig, error) {
	var ps ParsedSig
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "(") {
		return ps, fmt.Errorf("snp: signature params must start with (")
	}
	depth := 0
	inStr := false
	end := -1
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr {
			if ch == '\\' {
				i++
				continue
			}
			if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return ps, fmt.Errorf("snp: unterminated component list")
	}
	inner := s[1:end]
	ps.Components = splitSpaceComponents(inner)
	rest := s[end+1:]
	ps.ParamsLine = s
	for rest != "" {
		if rest[0] != ';' {
			return ps, fmt.Errorf("snp: bad signature param separator")
		}
		rest = rest[1:]
		k, v, tail, err := cutParam(rest)
		if err != nil {
			return ps, err
		}
		rest = tail
		switch k {
		case "created":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return ps, fmt.Errorf("snp: created invalid")
			}
			ps.Created = n
		case "nonce":
			ps.Nonce = unquote(v)
		case "keyid":
			ps.KeyID = unquote(v)
		case "alg":
			ps.Alg = unquote(v)
		case "tag":
			ps.Tag = unquote(v)
		}
	}
	return ps, nil
}

func cutParam(s string) (key, val, rest string, err error) {
	i := strings.IndexAny(s, "=;")
	if i < 0 || s[i] != '=' {
		return "", "", "", fmt.Errorf("snp: signature param missing value")
	}
	key = strings.TrimSpace(s[:i])
	rest = s[i+1:]
	if strings.HasPrefix(rest, `"`) {
		j := 1
		for j < len(rest) {
			if rest[j] == '\\' {
				j += 2
				continue
			}
			if rest[j] == '"' {
				break
			}
			j++
		}
		if j >= len(rest) {
			return "", "", "", fmt.Errorf("snp: unterminated string param")
		}
		val = rest[:j+1]
		rest = rest[j+1:]
		return key, val, rest, nil
	}
	j := strings.IndexByte(rest, ';')
	if j < 0 {
		val, rest = rest, ""
	} else {
		val, rest = rest[:j], rest[j:]
	}
	return key, strings.TrimSpace(val), rest, nil
}

func unquote(v string) string {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		if u, err := strconv.Unquote(v); err == nil {
			return u
		}
		return v[1 : len(v)-1]
	}
	return v
}

// splitSpaceComponents splits the inside of a component list on spaces that
// are outside quoted strings (params such as ;key="sig1" stay attached).
func splitSpaceComponents(s string) []string {
	var out []string
	var cur strings.Builder
	inStr := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr {
			cur.WriteByte(ch)
			if ch == '\\' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
			cur.WriteByte(ch)
		case ' ', '\t':
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// splitHeaderEntries splits a header value on commas that are outside of
// parentheses, quoted strings and byte sequences (:...:).
func splitHeaderEntries(s string) []string {
	var out []string
	depth := 0
	inStr := false
	inB64 := false
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr {
			if ch == '\\' {
				i++
				continue
			}
			if ch == '"' {
				inStr = false
			}
			continue
		}
		if inB64 {
			if ch == ':' {
				inB64 = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ':':
			inB64 = true
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	if start < len(s) {
		if ent := strings.TrimSpace(s[start:]); ent != "" {
			out = append(out, ent)
		}
	}
	return out
}

// RequestLike carries the request fields needed to rebuild a signature base.
type RequestLike struct {
	Method    string
	Authority string
	Path      string
	Query     string
	Headers   map[string]string // lowercase header names
}

// VerifySignature checks one ParsedSig against the covered components and key.
// It returns the signature base that was verified (useful for debugging).
func VerifySignature(comps []Component, ps ParsedSig, pk *ecdsa.PublicKey) error {
	// Every component named in the signature params must be present in comps
	// with the exact identifier; extra covered components are not allowed to
	// be silently added by the verifier.
	have := map[string]string{}
	for _, c := range comps {
		have[c.ID] = c.Value
	}
	var base strings.Builder
	for _, id := range ps.Components {
		v, ok := have[id]
		if !ok {
			return fmt.Errorf("snp: covered component %s is missing", id)
		}
		base.WriteString(id)
		base.WriteString(": ")
		base.WriteString(v)
		base.WriteByte('\n')
	}
	base.WriteString(`"@signature-params": `)
	base.WriteString(ps.ParamsLine)
	if !VerifyRaw(pk, []byte(base.String()), ps.Raw) {
		return fmt.Errorf("snp: signature verification failed")
	}
	return nil
}

// CheckFreshness enforces the ±60 s created window and nonce syntax.
func CheckFreshness(ps ParsedSig, now time.Time, skew time.Duration) bool {
	if ps.Alg != SigAlg || ps.Tag != SigTag {
		return false
	}
	if ps.Nonce == "" || len(ps.Nonce) > 128 {
		return false
	}
	if nb, err := B64Decode(ps.Nonce); err != nil || len(nb) < 16 {
		return false
	}
	if ps.KeyID == "" {
		return false
	}
	d := now.Unix() - ps.Created
	if d < 0 {
		d = -d
	}
	return d <= int64(skew/time.Second)
}

// AppendHeaderEntry appends a comma-separated entry to an existing header value.
func AppendHeaderEntry(existing, entry string) string {
	if existing == "" {
		return entry
	}
	return existing + ", " + entry
}
