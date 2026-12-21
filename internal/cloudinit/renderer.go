// Package cloudinit renders the vCD initscript and worker cloud-init user-data.
//
// The render is a pure function of Params: two calls with the same Params
// produce byte-identical output, which is what makes a guest reproducible and
// diffable. Every generated file carries a render stamp (version + template
// hash) so a VM can be traced back to the build that created it, and the
// NoCloud instance-id carries a spec hash so cloud-init re-runs exactly when
// the spec changed (see customization-phases.md §5).
package cloudinit

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"text/template"
)

// RenderVersion is bumped whenever the rendered output changes in a way that
// matters to a running guest. It is stamped into every generated file.
const RenderVersion = "0.11.0"

//go:embed templates/*.tmpl
var templatesFS embed.FS

// DiskParam describes one additional data disk for the Option A layout.
//
// Bus and Unit are the SCSI address the platform attached the disk at, and they
// are the identity the guest uses: it resolves /dev/disk/by-path/...-scsi-<bus>
// :<unit>:0 instead of a kernel letter. Letters follow the order the guest
// happened to enumerate its disks in and are not stable across clones - a
// controller-made worker came up with the 30G disk as sdb and the 10G one as
// sdc, and it never joined the cluster. TempMount is the temporary mount used
// while copying the old contents; Mount is the final fstab mount point (e.g.
// /var or /var/lib). RsyncExcludes are relative to Mount and keep nested final
// mounts out of the parent copy (e.g. /lib for /var).
type DiskParam struct {
	Bus           int
	Unit          int
	VG            string
	LV            string
	TempMount     string
	Mount         string
	FSType        string
	SizeGB        int32
	RsyncExcludes []string
}

// UserParam is one local login account rendered into cloud-init user-data.
type UserParam struct {
	Name              string
	UID               int32
	GID               int32
	Gecos             string
	Shell             string
	PasswordHash      string
	SSHAuthorizedKeys []string
}

// Params is the full input for rendering a worker bootstrap.
type Params struct {
	NodeName string
	// NodeNameLower is the same name in the spelling the kubelet registers (a
	// Node name is lower case). The guest's own /etc/hosts lines use it, so the
	// node resolves itself and its peers under one spelling; hostname/fqdn keep
	// NodeName, the VM's own case, because that is the name the operator sees.
	NodeNameLower  string
	NodeIP         string
	CIDRPrefix     string // e.g. "24"
	GatewayIP      string
	NICName        string
	DNSServersJSON string // JSON array, e.g. ["8.8.8.8","1.1.1.1"]
	// DNSServersLine is the same list space-separated, for the resolved
	// drop-in (systemd reads DNS= that way, not JSON).
	DNSServersLine string
	// Users is the full list of local login accounts to create. When non-empty
	// it takes precedence over the legacy single-account fields below; when
	// empty, OSUser and its fields describe one account.
	Users []UserParam
	// OSUser, OSPasswordHash, OSUserUID, OSUserGID, OSUserGecos and
	// SSHAuthorizedKeys are the legacy single-account fields. They stay for
	// callers and Params built before users existed; Render folds them into
	// Users when Users is empty.
	OSUser            string
	OSPasswordHash    string
	OSUserUID         int32
	OSUserGID         int32
	OSUserGecos       string
	SSHAuthorizedKeys []string
	SSHAllowedSources []string
	// Timezone is the guest system time zone; empty keeps the image default.
	Timezone string
	// SSSDConfig is the complete /etc/sssd/sssd.conf content. Empty leaves
	// SSSD untouched; non-empty installs/enables SSSD and wires PAM/NSS.
	SSSDConfig string
	// SudoersGroups are group names granted passwordless sudo in
	// /etc/sudoers.d/nodescale-groups.
	SudoersGroups []string
	// AccessGroups are user/group names added as "+:<name>:ALL" to
	// /etc/security/access.conf.
	AccessGroups []string
	K8sVersion   string // apt version, e.g. "1.35.9-1.1"
	K8sMinorRepo string // e.g. "v1.35"
	// CriToolsVersion is the apt version of cri-tools (crictl), e.g.
	// "1.35.0-1.1". Empty installs whatever the Kubernetes source carries; the
	// Terraform baseline installs it from the release matrix, so a worker
	// without it is missing crictl entirely.
	CriToolsVersion string
	// K8sAptSource is the site mirror for the Kubernetes packages. Empty keeps
	// the public pkgs.k8s.io repository.
	K8sAptSource string
	// K8sAptKeyURL is the keyring the source is signed with. Empty keeps the
	// image's keyrings.
	K8sAptKeyURL string
	// ContainerdVersion is the apt version the guest must converge to. Empty
	// accepts whatever the image carries.
	ContainerdVersion string
	JoinEndpoint      string // e.g. "192.168.100.2:6443"
	JoinCommand       string
	Disks             []DiskParam
	// HostsLines is what /etc/hosts gains beyond the guest's own line: the
	// cluster's nodes by name and address, the way the Terraform baseline
	// writes them.
	HostsLines []string
	// NTPServers are written into chrony.conf in a marked block. Empty keeps
	// the image's configuration.
	NTPServers []string
	// CACerts are PEM blocks the guest trusts: each becomes a file under
	// /usr/local/share/ca-certificates and one update-ca-certificates run.
	CACerts []string
	// SysctlNames are those keys alone, in the same order, for the guest's
	// post-apply check.
	SysctlNames []string
	// Sysctls are "key = value" lines written after the kernel modules load,
	// so a conntrack parameter is not silently dropped by a missing module.
	Sysctls []string
	// KernelModules are modprobe'd and persisted before the sysctls apply.
	KernelModules []string
	// ContainerdSandboxImage is the pause image containerd hands to the
	// runtime. Empty keeps the installed binary's default.
	ContainerdSandboxImage string
	// ContainerdMirrors are the registry hosts, sorted, with their endpoints.
	// Empty means every registry is reached directly.
	ContainerdMirrors []MirrorParam
	// ContainerdInsecure disables TLS verification for those endpoints.
	ContainerdInsecure bool
	// ContainerdFullConfig, when set, is written to /etc/containerd/config.toml
	// verbatim and no drop-in is generated.
	ContainerdFullConfig string
	// AptMirror replaces the image's package sources. Empty keeps them.
	AptMirror string
	// AptSuites and AptComponents override the derived suites and the default
	// component set; empty keeps them.
	AptSuites     []string
	AptComponents []string
}

// MirrorParam is one registry host and the endpoints containerd may pull it
// from. The controller sorts the host list so two renders are identical.
type MirrorParam struct {
	Host      string
	Endpoints []string
}

// Mirrors converts a pool's map into the sorted slice the template ranges over.
// A map has no order, and the guest file would otherwise differ between two
// renders of the same pool.
func Mirrors(in map[string][]string) []MirrorParam {
	hosts := make([]string, 0, len(in))
	for host, endpoints := range in {
		if len(endpoints) == 0 {
			continue
		}
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	out := make([]MirrorParam, 0, len(hosts))
	for _, host := range hosts {
		out = append(out, MirrorParam{Host: host, Endpoints: append([]string(nil), in[host]...)})
	}
	return out
}

// Renderer renders the templates.
type Renderer struct {
	userDataTpl   *template.Template
	initscriptTpl *template.Template
	diskSetupTpl  *template.Template
	layoutTpl     *template.Template
	ensureTpl     *template.Template
	growTpl       *template.Template
	growDataTpl   *template.Template
	stamp         string
}

// New parses the embedded templates and hashes them into the render stamp.
func New() (*Renderer, error) {
	ud, err := template.ParseFS(templatesFS, "templates/worker-userdata.yaml.tmpl")
	if err != nil {
		return nil, fmt.Errorf("parse user-data template: %w", err)
	}
	is, err := template.ParseFS(templatesFS, "templates/node-initscript.sh.tmpl")
	if err != nil {
		return nil, fmt.Errorf("parse initscript template: %w", err)
	}
	diskSetup, err := template.ParseFS(templatesFS, "templates/prepare-data-disks.sh.tmpl")
	if err != nil {
		return nil, fmt.Errorf("parse disk setup template: %w", err)
	}
	layout, err := template.ParseFS(templatesFS, "templates/verify-layout.sh.tmpl")
	if err != nil {
		return nil, fmt.Errorf("parse layout template: %w", err)
	}
	ensure, err := template.ParseFS(templatesFS, "templates/ensure-layout.sh.tmpl")
	if err != nil {
		return nil, fmt.Errorf("parse layout repair template: %w", err)
	}
	grow, err := template.ParseFS(templatesFS, "templates/grow-root.sh.tmpl")
	if err != nil {
		return nil, fmt.Errorf("parse root grow template: %w", err)
	}
	growData, err := template.ParseFS(templatesFS, "templates/grow-data-disks.sh.tmpl")
	if err != nil {
		return nil, fmt.Errorf("parse data disk grow template: %w", err)
	}
	hash, err := templateHash()
	if err != nil {
		return nil, err
	}
	return &Renderer{
		userDataTpl:   ud,
		initscriptTpl: is,
		diskSetupTpl:  diskSetup,
		layoutTpl:     layout,
		ensureTpl:     ensure,
		growTpl:       grow,
		growDataTpl:   growData,
		stamp:         fmt.Sprintf("render=%s hash=%s", RenderVersion, hash),
	}, nil
}

// Stamp identifies the render, e.g. "render=0.2.0 hash=1a2b3c4d5e6f". It is
// written into the generated files and into VM metadata by the controller.
func (r *Renderer) Stamp() string { return r.stamp }

// Render returns the cloud-init user-data and the vCD customization initscript.
func (r *Renderer) Render(p Params) (userData string, initscript string, err error) {
	users := normalizeUsers(p)
	p.Users = users
	specHash := specHash8(p)

	var layout bytes.Buffer
	if err := r.layoutTpl.Execute(&layout, p); err != nil {
		return "", "", fmt.Errorf("render layout check: %w", err)
	}
	var ensure bytes.Buffer
	if err := r.ensureTpl.Execute(&ensure, p); err != nil {
		return "", "", fmt.Errorf("render layout repair: %w", err)
	}
	var grow bytes.Buffer
	if err := r.growTpl.Execute(&grow, p); err != nil {
		return "", "", fmt.Errorf("render root grow: %w", err)
	}
	var growData bytes.Buffer
	if err := r.growDataTpl.Execute(&growData, p); err != nil {
		return "", "", fmt.Errorf("render data disk grow: %w", err)
	}

	var ds bytes.Buffer
	if err := r.diskSetupTpl.Execute(&ds, p); err != nil {
		return "", "", fmt.Errorf("render disk setup: %w", err)
	}

	type caFile struct{ Path, Content string }
	var caFiles []caFile
	for i, pem := range p.CACerts {
		caFiles = append(caFiles, caFile{
			Path:    fmt.Sprintf("/usr/local/share/ca-certificates/nodescale-%02d.crt", i),
			Content: indentLines(strings.TrimSpace(pem), 6),
		})
	}
	sysctlFile := ""
	if len(p.Sysctls) > 0 {
		sysctlFile = indentLines(strings.Join(p.Sysctls, "\n"), 6)
	}
	fullConfigFile := ""
	if p.ContainerdFullConfig != "" {
		fullConfigFile = indentLines(strings.TrimSpace(p.ContainerdFullConfig), 6)
	}
	sssdConfigFile := ""
	if p.SSSDConfig != "" {
		sssdConfigFile = indentLines(strings.TrimSpace(p.SSSDConfig), 6)
	}

	var passwordUsers []UserParam
	for _, u := range users {
		if u.PasswordHash != "" {
			passwordUsers = append(passwordUsers, u)
		}
	}
	var ud bytes.Buffer
	if err := r.userDataTpl.Execute(&ud, struct {
		Params
		RenderStamp     string
		LayoutScript    string
		EnsureScript    string
		GrowScript      string
		GrowDataScript  string
		DiskSetupScript string
		CACertFiles     []caFile
		SysctlFile      string
		FullConfigFile  string
		SSSDConfigFile  string
		PasswordUsers   []UserParam
	}{p, r.stamp, indentLines(layout.String(), 6), indentLines(ensure.String(), 6),
		indentLines(grow.String(), 6), indentLines(growData.String(), 6),
		indentLines(ds.String(), 6), caFiles, sysctlFile, fullConfigFile, sssdConfigFile, passwordUsers}); err != nil {
		return "", "", fmt.Errorf("render user-data: %w", err)
	}
	gz, err := base64Gzip(ud.Bytes())
	if err != nil {
		return "", "", err
	}

	var is bytes.Buffer
	if err := r.initscriptTpl.Execute(&is, struct {
		Params
		RenderStamp       string
		SpecHash8         string
		CloudInitBase64Gz string
		DiskSetupScript   string
	}{p, r.stamp, specHash, gz, ds.String()}); err != nil {
		return "", "", fmt.Errorf("render initscript: %w", err)
	}
	return ud.String(), is.String(), nil
}

// normalizeUsers resolves the effective account list. The legacy single
// account remains supported: when Users is empty, OSUser becomes the one user.
// Empty shells default to /bin/bash, and slices are copied so a render cannot
// alias or mutate the caller's Params.
func normalizeUsers(p Params) []UserParam {
	var out []UserParam
	if len(p.Users) > 0 {
		out = make([]UserParam, 0, len(p.Users))
		for _, u := range p.Users {
			u.SSHAuthorizedKeys = append([]string(nil), u.SSHAuthorizedKeys...)
			out = append(out, u)
		}
	} else if p.OSUser != "" {
		out = []UserParam{{
			Name:              p.OSUser,
			UID:               p.OSUserUID,
			GID:               p.OSUserGID,
			Gecos:             p.OSUserGecos,
			PasswordHash:      p.OSPasswordHash,
			SSHAuthorizedKeys: append([]string(nil), p.SSHAuthorizedKeys...),
		}}
	}
	for i := range out {
		if strings.TrimSpace(out[i].Shell) == "" {
			out[i].Shell = "/bin/bash"
		}
	}
	return out
}

// specHash8 identifies the *spec* a guest was built from, deliberately
// excluding secrets (the join token) and the credentials: a re-created VM with
// a fresh token must not look like "the same instance" to cloud-init, and a
// changed disk layout or image must.
func specHash8(p Params) string {
	var b strings.Builder
	for _, f := range []string{
		p.NodeName, p.NodeIP, p.CIDRPrefix, p.GatewayIP, p.NICName,
		p.DNSServersJSON, p.K8sVersion, p.K8sMinorRepo, p.JoinEndpoint,
		p.K8sAptSource, p.K8sAptKeyURL, p.ContainerdVersion, p.CriToolsVersion,
		p.Timezone, p.SSSDConfig, strings.Join(p.SudoersGroups, ","),
		strings.Join(p.AccessGroups, ","),
	} {
		b.WriteString(f)
		b.WriteByte('|')
	}
	// Every local account is part of the identity: a recreated VM with another
	// account set, uid/gid, password hash or key list is not the same instance.
	for _, u := range normalizeUsers(p) {
		fmt.Fprintf(&b, "%s:%d:%d:%s:%s:%s:%s|", u.Name, u.UID, u.GID, u.Gecos, u.Shell,
			u.PasswordHash, strings.Join(u.SSHAuthorizedKeys, "\n"))
	}
	for _, d := range p.Disks {
		fmt.Fprintf(&b, "%d:%d/%s/%s/%s/%s/%s/%d/%s|",
			d.Bus, d.Unit, d.VG, d.LV, d.TempMount, d.Mount, d.FSType, d.SizeGB,
			strings.Join(d.RsyncExcludes, ","))
	}
	// The guest policy is part of the identity too: a recreated VM whose NTP,
	// CA bundle or containerd config changed is not "the same instance".
	b.WriteString(strings.Join(p.NTPServers, ","))
	b.WriteByte('|')
	b.WriteString(strings.Join(p.CACerts, ","))
	b.WriteByte('|')
	b.WriteString(strings.Join(p.Sysctls, ","))
	b.WriteByte('|')
	b.WriteString(strings.Join(p.KernelModules, ","))
	b.WriteByte('|')
	b.WriteString(p.ContainerdSandboxImage)
	b.WriteByte('|')
	for _, m := range p.ContainerdMirrors {
		fmt.Fprintf(&b, "%s=%s,", m.Host, strings.Join(m.Endpoints, "+"))
	}
	b.WriteByte('|')
	fmt.Fprintf(&b, "%t", p.ContainerdInsecure)
	b.WriteByte('|')
	b.WriteString(p.ContainerdFullConfig)
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])[:8]
}

// CACertBlocks splits a PEM bundle into individual certificates. A guest needs
// one file per certificate: update-ca-certificates reads the directory and
// skips a file that holds several blocks it cannot order.
func CACertBlocks(bundle string) []string {
	var out []string
	const begin = "-----BEGIN CERTIFICATE-----"
	const end = "-----END CERTIFICATE-----"
	rest := bundle
	for {
		i := strings.Index(rest, begin)
		if i < 0 {
			return out
		}
		rest = rest[i:]
		j := strings.Index(rest, end)
		if j < 0 {
			return out
		}
		j += len(end)
		out = append(out, normalizePEM(rest[:j]))
		rest = rest[j:]
	}
}

// SSHKeyLines builds the authorized-key list from the inline key and the
// content of sshAuthorizedKeysRef. The inline key comes first, then the keys in
// the order the store lists them; duplicates are dropped, so a key that is both
// inline and in the store is installed once. Blank lines and lines starting
// with "#" are ignored, which is what makes a commented store usable.
//
// A key is not validated: cloud-init and sshd reject what they cannot parse,
// and the operator's own key material is the only thing that can be wrong.
func SSHKeyLines(inline, fromRef string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(line string) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || seen[line] {
			return
		}
		seen[line] = true
		out = append(out, line)
	}
	add(inline)
	for _, line := range strings.Split(fromRef, "\n") {
		add(line)
	}
	return out
}

// normalizePEM removes the indentation a block picks up when it is copied out
// of a YAML block scalar: Terraform's user-data holds the CA bundle under
// "ca_certs: - |", so every body line keeps the two spaces of that block and
// OpenSSL refuses a certificate whose base64 lines start with a space. Empty
// lines are dropped for the same reason: the parser stops at the first one.
func normalizePEM(block string) string {
	lines := strings.Split(block, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// SysctlNames is the sorted key list of a sysctl map. The guest checks each
// key after "sysctl --system": sysctl silently skips a parameter whose module
// is not loaded, and the guest then looks configured while the value never
// took effect.
func SysctlNames(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// SysctlLines renders a sysctl map as sorted "key = value" lines, so a pool
// always produces the same file.
func SysctlLines(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, fmt.Sprintf("%s = %s", k, m[k]))
	}
	return out
}

// templateHash fingerprints the embedded templates so a rendered guest can be
// traced to the exact build that produced it.
func templateHash() (string, error) {
	names, err := fs.Glob(templatesFS, "templates/*.tmpl")
	if err != nil {
		return "", err
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		content, err := templatesFS.ReadFile(name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s:%d\n", name, len(content))
		h.Write(content)
	}
	return hex.EncodeToString(h.Sum(nil))[:12], nil
}

// indentLines prefixes every non-empty line with n spaces so a rendered script
// can be embedded in a YAML block scalar.
func indentLines(s string, n int) string {
	pad := strings.Repeat(" ", n)
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			lines[i] = ""
			continue
		}
		lines[i] = pad + line
	}
	return strings.Join(lines, "\n")
}

func base64Gzip(in []byte) (string, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(in); err != nil {
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}
