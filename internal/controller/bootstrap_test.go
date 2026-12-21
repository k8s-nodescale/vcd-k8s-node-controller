package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "github.com/k8s-nodescale/vcd-k8s-node-controller/api/v1alpha1"
)

const testCABundle = `# environment roots
-----BEGIN CERTIFICATE-----
MIIBszCCAVmgAwIBAgIUTESTROOT
-----END CERTIFICATE-----
-----BEGIN CERTIFICATE-----
MIIBszCCAVmgAwIBAgIUTESTROOTG2
-----END CERTIFICATE-----
`

func bootstrapReconciler(t *testing.T, objs ...runtime.Object) *WorkerPoolReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := infrav1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return &WorkerPoolReconciler{
		Client:             fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build(),
		Scheme:             scheme,
		PodNamespace:       "nodescale-system",
		BootstrapConfigMap: "nodescale-bootstrap",
	}
}

func bootstrapPool(bootstrap infrav1.BootstrapConfig) *infrav1.K8sWorkerPool {
	return &infrav1.K8sWorkerPool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-a", Namespace: "cluster-a"},
		Spec:       infrav1.K8sWorkerPoolSpec{Bootstrap: bootstrap},
	}
}

func installationConfigMap(t *testing.T, body string) *corev1.ConfigMap {
	t.Helper()
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nodescale-bootstrap", Namespace: "nodescale-system"},
		Data:       map[string]string{"bootstrap.yaml": body},
	}
}

func TestMergeContainerdIsPerField(t *testing.T) {
	base := &infrav1.ContainerdConfig{
		SandboxImage:       "registry.example.com/pause:3.9",
		Mirrors:            map[string][]string{"docker.io": {"http://mirror.example.com"}},
		InsecureSkipVerify: true,
	}
	override := &infrav1.ContainerdConfig{SandboxImage: "registry.example.com/pause:3.10"}
	got := mergeContainerd(base, override)
	if got.SandboxImage != "registry.example.com/pause:3.10" {
		t.Errorf("the pool's pause image did not win: %q", got.SandboxImage)
	}
	if len(got.Mirrors) != 1 || got.Mirrors["docker.io"][0] != "http://mirror.example.com" {
		t.Errorf("the installation mirrors were dropped: %#v", got.Mirrors)
	}
	if !got.InsecureSkipVerify {
		t.Error("the installation's insecure_skip_verify was dropped")
	}

	if got := mergeContainerd(base, nil); got == nil || got.SandboxImage != base.SandboxImage {
		t.Errorf("a pool without containerd config lost the defaults: %#v", got)
	}
	if got := mergeContainerd(nil, override); got == nil || got.SandboxImage != override.SandboxImage {
		t.Errorf("a pool without installation defaults lost its own value: %#v", got)
	}
	if got := mergeContainerd(nil, nil); got != nil {
		t.Errorf("no configuration at all must stay nil, got %#v", got)
	}
	// The base is not mutated: it is read again for the next pool.
	if base.SandboxImage != "registry.example.com/pause:3.9" {
		t.Error("mergeContainerd modified the installation defaults")
	}
}

func TestValidateGuestPolicy(t *testing.T) {
	cases := []struct {
		name string
		in   infrav1.BootstrapConfig
		want string
	}{
		{name: "empty", in: infrav1.BootstrapConfig{}},
		{
			name: "valid",
			in: infrav1.BootstrapConfig{
				NTPServers:    []string{"ntp1.example.com", "192.0.2.123"},
				Sysctls:       map[string]string{"net.core.rmem_max": "67108864", "vm.max_map_count": "262144"},
				KernelModules: []string{"nf_conntrack"},
				Containerd: &infrav1.ContainerdConfig{
					Mirrors: map[string][]string{"docker.io": {"http://mirror.example.com"}},
				},
			},
		},
		{
			name: "sysctl key with a space",
			in:   infrav1.BootstrapConfig{Sysctls: map[string]string{"net.core.rmem max": "1"}},
			want: "not a sysctl name",
		},
		{
			name: "sysctl key with a newline",
			in:   infrav1.BootstrapConfig{Sysctls: map[string]string{"net.core.rmem_max\nvm.swappiness": "1"}},
			want: "not a sysctl name",
		},
		{
			name: "sysctl empty value",
			in:   infrav1.BootstrapConfig{Sysctls: map[string]string{"net.core.rmem_max": "  "}},
			want: "one non-empty line",
		},
		{
			name: "sysctl value with a newline",
			in:   infrav1.BootstrapConfig{Sysctls: map[string]string{"net.core.rmem_max": "1\nvm.swappiness = 0"}},
			want: "one non-empty line",
		},
		{
			name: "ntp server with a space",
			in:   infrav1.BootstrapConfig{NTPServers: []string{"ntp1.example.com iburst"}},
			want: "spec.bootstrap.ntpServers",
		},
		{
			name: "empty ntp server",
			in:   infrav1.BootstrapConfig{NTPServers: []string{""}},
			want: "spec.bootstrap.ntpServers",
		},
		{
			name: "module with a newline",
			in:   infrav1.BootstrapConfig{KernelModules: []string{"nf_conntrack\nbr_netfilter"}},
			want: "spec.bootstrap.kernelModules",
		},
		{
			name: "mirror host with a quote",
			in: infrav1.BootstrapConfig{Containerd: &infrav1.ContainerdConfig{
				Mirrors: map[string][]string{`doc"ker.io`: {"http://mirror.example.com"}},
			}},
			want: "not a registry host",
		},
		{
			name: "mirror without endpoints",
			in: infrav1.BootstrapConfig{Containerd: &infrav1.ContainerdConfig{
				Mirrors: map[string][]string{"docker.io": {}},
			}},
			want: "at least one endpoint",
		},
		{
			name: "endpoint with a space",
			in: infrav1.BootstrapConfig{Containerd: &infrav1.ContainerdConfig{
				Mirrors: map[string][]string{"docker.io": {"http://mirror.example.com extra"}},
			}},
			want: "not an endpoint",
		},
		{
			name: "valid timezone and groups",
			in: infrav1.BootstrapConfig{
				Timezone:      "Europe/Moscow",
				SudoersGroups: []string{"0000-dl-unixauth-l2paas"},
				AccessGroups:  []string{"0000-dl-unixauth-l2paas", "unixmws", "0000 G Unix Admin"},
			},
		},
		{
			name: "timezone with a shell quote",
			in:   infrav1.BootstrapConfig{Timezone: "Europe/Moscow'; touch /tmp/x"},
			want: "spec.bootstrap.timezone",
		},
		{
			name: "sudoers group with whitespace",
			in:   infrav1.BootstrapConfig{SudoersGroups: []string{"bad group"}},
			want: "spec.bootstrap.sudoersGroups",
		},
		{
			name: "access group with colon",
			in:   infrav1.BootstrapConfig{AccessGroups: []string{"bad:group"}},
			want: "spec.bootstrap.accessGroups",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := validateGuestPolicy(tc.in)
			if tc.want == "" {
				if got != "" {
					t.Fatalf("unexpected rejection: %s", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want a message containing %q", got, tc.want)
			}
		})
	}
}

// TestEffectiveBootstrapMergesInstallationDefaults is the precedence rule: a
// field the pool names is the pool's, everything else comes from the ConfigMap
// the chart renders.
func TestEffectiveBootstrapMergesInstallationDefaults(t *testing.T) {
	r := bootstrapReconciler(t, installationConfigMap(t, `
ntpServers: [ntp1.example.com, ntp2.example.com]
sysctls:
  net.netfilter.nf_conntrack_max: "2621440"
kernelModules: [nf_conntrack]
containerd:
  sandboxImage: registry.example.com/pause:3.9
  insecureSkipVerify: true
  mirrors:
    docker.io: ["http://mirror.example.com"]
`))
	pool := bootstrapPool(infrav1.BootstrapConfig{
		NTPServers: []string{"ntp3.example.com"},
		Containerd: &infrav1.ContainerdConfig{SandboxImage: "registry.example.com/pause:3.10"},
	})

	got, err := r.effectiveBootstrap(context.Background(), pool)
	if err != nil {
		t.Fatalf("effectiveBootstrap: %v", err)
	}
	if len(got.NTPServers) != 1 || got.NTPServers[0] != "ntp3.example.com" {
		t.Errorf("the pool's NTP servers did not win: %#v", got.NTPServers)
	}
	if len(got.Sysctls) != 1 || got.Sysctls[0] != "net.netfilter.nf_conntrack_max = 2621440" {
		t.Errorf("the installation sysctls were not applied: %#v", got.Sysctls)
	}
	if len(got.KernelModules) != 1 || got.KernelModules[0] != "nf_conntrack" {
		t.Errorf("the installation kernel modules were not applied: %#v", got.KernelModules)
	}
	if got.ContainerdSandboxImage != "registry.example.com/pause:3.10" {
		t.Errorf("the pool's pause image did not win: %q", got.ContainerdSandboxImage)
	}
	if len(got.ContainerdMirrors) != 1 || got.ContainerdMirrors[0].Host != "docker.io" ||
		got.ContainerdMirrors[0].Endpoints[0] != "http://mirror.example.com" {
		t.Errorf("the installation mirrors were not carried: %#v", got.ContainerdMirrors)
	}
	if !got.ContainerdInsecure {
		t.Error("the installation's insecure_skip_verify was dropped")
	}
}

// The sshd AllowUsers list follows the same precedence as the rest of the guest
// policy: the Terraform baseline writes it once for the installation, and a pool
// that names its own keeps it. Without the merge a worker created by the
// controller on a platform whose Terraform sets allowed_ssh_ips would keep the
// image's list and be unreachable from where SSH is actually allowed.
func TestEffectiveBootstrapMergesSSHAllowedSources(t *testing.T) {
	r := bootstrapReconciler(t, installationConfigMap(t, `
sshAllowedSources: ["*@10.97.6.219", "*@10.99.231.0/24"]
`))
	pool := bootstrapPool(infrav1.BootstrapConfig{})

	got, err := r.effectiveBootstrap(context.Background(), pool)
	if err != nil {
		t.Fatalf("effectiveBootstrap: %v", err)
	}
	if len(got.SSHAllowedSources) != 2 || got.SSHAllowedSources[1] != "*@10.99.231.0/24" {
		t.Fatalf("the installation's allow list was not carried: %#v", got.SSHAllowedSources)
	}

	pool.Spec.Bootstrap.SSHAllowedSources = []string{"*@192.168.100.0/24"}
	got, err = r.effectiveBootstrap(context.Background(), pool)
	if err != nil {
		t.Fatalf("effectiveBootstrap: %v", err)
	}
	if len(got.SSHAllowedSources) != 1 || got.SSHAllowedSources[0] != "*@192.168.100.0/24" {
		t.Fatalf("the pool's allow list did not win: %#v", got.SSHAllowedSources)
	}
}

// TestEffectiveBootstrapResolvesCARefs covers both scopes: a pool reference
// resolves in the pool's namespace, an installation default in the controller's.
// The apt policy merges field by field like the rest: a pool that names only a
// mirror still gets the installation's suites and components.
func TestEffectiveBootstrapMergesAptPerField(t *testing.T) {
	r := bootstrapReconciler(t, installationConfigMap(t, `
apt:
  mirror: https://mirror.example.com/ubuntu-noble
  components: [main, universe]
`))
	pool := bootstrapPool(infrav1.BootstrapConfig{
		Apt: &infrav1.AptConfig{Mirror: "https://pool.example.com/ubuntu-noble"},
	})

	got, err := r.effectiveBootstrap(context.Background(), pool)
	if err != nil {
		t.Fatalf("effectiveBootstrap: %v", err)
	}
	if got.AptMirror != "https://pool.example.com/ubuntu-noble" {
		t.Errorf("the pool's mirror did not win: %q", got.AptMirror)
	}
	if len(got.AptComponents) != 2 || got.AptComponents[0] != "main" {
		t.Errorf("the installation components were dropped: %#v", got.AptComponents)
	}

	// A pool that names a suite keeps its own and still inherits the mirror.
	pool2 := bootstrapPool(infrav1.BootstrapConfig{
		Apt: &infrav1.AptConfig{Mirror: "https://pool.example.com/x", Suites: []string{"custom"}},
	})
	got2, err := r.effectiveBootstrap(context.Background(), pool2)
	if err != nil {
		t.Fatalf("effectiveBootstrap: %v", err)
	}
	if len(got2.AptSuites) != 1 || got2.AptSuites[0] != "custom" {
		t.Errorf("the pool's suites were dropped: %#v", got2.AptSuites)
	}
}

// A mirror that is not a URI would be written into the sources file verbatim,
// and apt would refuse to read it on a guest nobody can log in to.
func TestValidateGuestPolicyApt(t *testing.T) {
	cases := []struct {
		name string
		apt  *infrav1.AptConfig
		want bool
	}{
		{"empty", &infrav1.AptConfig{}, false},
		{"https", &infrav1.AptConfig{Mirror: "https://mirror.example.com/ubuntu"}, false},
		{"http", &infrav1.AptConfig{Mirror: "http://10.0.0.5/ubuntu"}, false},
		{"no scheme", &infrav1.AptConfig{Mirror: "mirror.example.com/ubuntu"}, true},
		{"ftp", &infrav1.AptConfig{Mirror: "ftp://mirror.example.com/ubuntu"}, true},
		{"space", &infrav1.AptConfig{Mirror: "https://mirror.example.com/ubuntu noble"}, true},
		{"bad suite", &infrav1.AptConfig{Mirror: "https://m.example.com", Suites: []string{"a b"}}, true},
		{"bad component", &infrav1.AptConfig{Mirror: "https://m.example.com", Components: []string{""}}, true},
	}
	for _, tc := range cases {
		msg := validateGuestPolicy(infrav1.BootstrapConfig{Apt: tc.apt})
		if (msg != "") != tc.want {
			t.Errorf("%s: got %q, want error=%v", tc.name, msg, tc.want)
		}
	}
}

func TestEffectiveBootstrapResolvesCARefs(t *testing.T) {
	poolCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-roots", Namespace: "cluster-a"},
		Data:       map[string]string{"ca.pem": testCABundle},
	}
	installCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nodescale-ca", Namespace: "nodescale-system"},
		Data:       map[string]string{"ca.pem": testCABundle},
	}
	installDefaults := installationConfigMap(t, `
caBundleRef:
  name: nodescale-ca
  key: ca.pem
`)

	t.Run("pool reference", func(t *testing.T) {
		r := bootstrapReconciler(t, poolCM, installCM, installDefaults)
		got, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{
			CABundleRef: &infrav1.ConfigKeyRef{Name: "cluster-roots", Key: "ca.pem"},
		}))
		if err != nil {
			t.Fatalf("effectiveBootstrap: %v", err)
		}
		if len(got.CACerts) != 2 {
			t.Fatalf("got %d certificates, want 2", len(got.CACerts))
		}
	})

	t.Run("installation reference resolves in the controller namespace", func(t *testing.T) {
		r := bootstrapReconciler(t, poolCM, installCM, installDefaults)
		got, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{}))
		if err != nil {
			t.Fatalf("effectiveBootstrap: %v", err)
		}
		if len(got.CACerts) != 2 {
			t.Fatalf("got %d certificates, want 2", len(got.CACerts))
		}
	})

	t.Run("installation reference does not resolve in the pool namespace", func(t *testing.T) {
		// The same name exists only in nodescale-system; a pool namespace lookup
		// would fail and report the wrong object.
		r := bootstrapReconciler(t, installCM, installDefaults)
		if _, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{})); err != nil {
			t.Fatalf("effectiveBootstrap: %v", err)
		}
	})

	t.Run("secret reference", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-roots", Namespace: "cluster-a"},
			Data:       map[string][]byte{"ca.pem": []byte(testCABundle)},
		}
		r := bootstrapReconciler(t, secret)
		r.BootstrapConfigMap = ""
		got, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{
			CABundleRef: &infrav1.ConfigKeyRef{Kind: "Secret", Name: "cluster-roots", Key: "ca.pem"},
		}))
		if err != nil {
			t.Fatalf("effectiveBootstrap: %v", err)
		}
		if len(got.CACerts) != 2 {
			t.Fatalf("got %d certificates, want 2", len(got.CACerts))
		}
	})

	t.Run("missing key is reported with the reference", func(t *testing.T) {
		r := bootstrapReconciler(t, poolCM, installCM, installDefaults)
		_, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{
			CABundleRef: &infrav1.ConfigKeyRef{Name: "cluster-roots", Key: "nope.pem"},
		}))
		if err == nil || !strings.Contains(err.Error(), `no key "nope.pem"`) {
			t.Fatalf("got %v, want a missing-key error", err)
		}
	})

	t.Run("bundle without a certificate is refused", func(t *testing.T) {
		empty := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-roots", Namespace: "cluster-a"},
			Data:       map[string]string{"ca.pem": "not a certificate\n"},
		}
		r := bootstrapReconciler(t, empty)
		r.BootstrapConfigMap = ""
		_, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{
			CABundleRef: &infrav1.ConfigKeyRef{Name: "cluster-roots", Key: "ca.pem"},
		}))
		if err == nil || !strings.Contains(err.Error(), "holds no PEM certificate") {
			t.Fatalf("got %v, want a refused bundle", err)
		}
	})
}

func TestEffectiveBootstrapRequiresTheNamedConfigMap(t *testing.T) {
	r := bootstrapReconciler(t)
	_, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{}))
	if err == nil || !strings.Contains(err.Error(), "nodescale-bootstrap") {
		t.Fatalf("got %v, want an error naming the missing ConfigMap", err)
	}
}

func TestEffectiveBootstrapWithoutInstallationDefaults(t *testing.T) {
	r := bootstrapReconciler(t)
	r.BootstrapConfigMap = ""
	got, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{}))
	if err != nil {
		t.Fatalf("effectiveBootstrap: %v", err)
	}
	if got.ContainerdSandboxImage != "" || len(got.ContainerdMirrors) != 0 || got.ContainerdInsecure {
		t.Errorf("unexpected container config without defaults: %#v", got)
	}
	if len(got.CACerts) != 0 || len(got.NTPServers) != 0 || len(got.Sysctls) != 0 {
		t.Errorf("unexpected policy without defaults: %#v", got)
	}
}

// TestEffectiveBootstrapFullConfigRef: the escape hatch owns the whole file and
// no drop-in is generated, so the guest keeps one source of truth.
func TestEffectiveBootstrapFullConfigRef(t *testing.T) {
	full := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-a-containerd", Namespace: "cluster-a"},
		Data:       map[string]string{"config.toml": "version = 2\n# site file\n"},
	}
	r := bootstrapReconciler(t, full)
	r.BootstrapConfigMap = ""
	got, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{
		Containerd: &infrav1.ContainerdConfig{
			ConfigRef: &infrav1.ConfigKeyRef{Name: "cluster-a-containerd", Key: "config.toml"},
		},
	}))
	if err != nil {
		t.Fatalf("effectiveBootstrap: %v", err)
	}
	if got.ContainerdFull == "" {
		t.Fatal("the full config was not read")
	}
	if got.ContainerdSandboxImage != "" || len(got.ContainerdMirrors) != 0 {
		t.Error("a full config still produced site values; the guest would load both")
	}
}

// I-30: the keys live in a ConfigMap/Secret so they can be rotated without
// editing the pool object. The inline key keeps working and comes first.
func TestEffectiveBootstrapReadsSSHKeysFromTheStore(t *testing.T) {
	const inline = "ssh-ed25519 AAAAINLINE ops@example.com"
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-keys", Namespace: "cluster-a"},
		Data: map[string][]byte{"authorized_keys": []byte(
			"# rotated 2026-11\nssh-ed25519 AAAACI ci@example.com\nssh-rsa AAAABACKUP backup@example.com\n")},
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-keys-cm", Namespace: "cluster-a"},
		Data:       map[string]string{"authorized_keys": "ssh-ed25519 AAAACM cm@example.com\n"},
	}

	t.Run("secret in the pool namespace", func(t *testing.T) {
		r := bootstrapReconciler(t, secret, configMap, installationConfigMap(t, ""))
		got, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{
			SSHAuthorizedKey:     inline,
			SSHAuthorizedKeysRef: &infrav1.ConfigKeyRef{Kind: "Secret", Name: "worker-keys", Key: "authorized_keys"},
		}))
		if err != nil {
			t.Fatalf("effectiveBootstrap: %v", err)
		}
		want := []string{inline, "ssh-ed25519 AAAACI ci@example.com", "ssh-rsa AAAABACKUP backup@example.com"}
		if len(got.SSHAuthorizedKeys) != len(want) {
			t.Fatalf("got %#v, want %#v", got.SSHAuthorizedKeys, want)
		}
		for i := range want {
			if got.SSHAuthorizedKeys[i] != want[i] {
				t.Errorf("key %d = %q, want %q", i, got.SSHAuthorizedKeys[i], want[i])
			}
		}
	})

	t.Run("configmap is the default kind", func(t *testing.T) {
		r := bootstrapReconciler(t, secret, configMap, installationConfigMap(t, ""))
		got, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{
			SSHAuthorizedKeysRef: &infrav1.ConfigKeyRef{Name: "worker-keys-cm", Key: "authorized_keys"},
		}))
		if err != nil {
			t.Fatalf("effectiveBootstrap: %v", err)
		}
		if len(got.SSHAuthorizedKeys) != 1 || got.SSHAuthorizedKeys[0] != "ssh-ed25519 AAAACM cm@example.com" {
			t.Fatalf("got %#v, want the ConfigMap key alone", got.SSHAuthorizedKeys)
		}
	})

	t.Run("a missing key names the field", func(t *testing.T) {
		r := bootstrapReconciler(t, secret, installationConfigMap(t, ""))
		_, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{
			SSHAuthorizedKeysRef: &infrav1.ConfigKeyRef{Kind: "Secret", Name: "worker-keys", Key: "nope"},
		}))
		if err == nil || !strings.Contains(err.Error(), "spec.bootstrap.sshAuthorizedKeysRef") {
			t.Fatalf("err = %v, want it to name spec.bootstrap.sshAuthorizedKeysRef", err)
		}
	})

	t.Run("a missing secret names the field", func(t *testing.T) {
		r := bootstrapReconciler(t, installationConfigMap(t, ""))
		_, err := r.effectiveBootstrap(context.Background(), bootstrapPool(infrav1.BootstrapConfig{
			SSHAuthorizedKeysRef: &infrav1.ConfigKeyRef{Kind: "Secret", Name: "absent", Key: "authorized_keys"},
		}))
		if err == nil || !strings.Contains(err.Error(), "spec.bootstrap.sshAuthorizedKeysRef") {
			t.Fatalf("err = %v, want it to name spec.bootstrap.sshAuthorizedKeysRef", err)
		}
	})
}

// A K8sWorkerPool is cluster-scoped, so a reference that names no namespace must
// resolve somewhere real: the controller's namespace, where the chart puts the
// shared objects. Otherwise every operator has to spell out nodescale-system for
// a Secret next to the controller.
func TestPoolReferencesDefaultToTheControllerNamespace(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-keys", Namespace: "nodescale-system"},
		Data:       map[string][]byte{"authorized_keys": []byte("ssh-ed25519 AAAACI ci@example.com\n")},
	}
	ca := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nodescale-ca", Namespace: "nodescale-system"},
		Data:       map[string]string{"ca-bundle.pem": testCABundle},
	}
	r := bootstrapReconciler(t, secret, ca, installationConfigMap(t, ""))

	pool := bootstrapPool(infrav1.BootstrapConfig{
		SSHAuthorizedKeysRef: &infrav1.ConfigKeyRef{Kind: "Secret", Name: "worker-keys", Key: "authorized_keys"},
		CABundleRef:          &infrav1.ConfigKeyRef{Kind: "ConfigMap", Name: "nodescale-ca", Key: "ca-bundle.pem"},
	})
	pool.Namespace = "" // cluster-scoped, as the CRD is

	got, err := r.effectiveBootstrap(context.Background(), pool)
	if err != nil {
		t.Fatalf("effectiveBootstrap: %v", err)
	}
	if len(got.SSHAuthorizedKeys) != 1 || got.SSHAuthorizedKeys[0] != "ssh-ed25519 AAAACI ci@example.com" {
		t.Fatalf("keys = %#v, want the Secret's key", got.SSHAuthorizedKeys)
	}
	if len(got.CACerts) != 2 {
		t.Fatalf("got %d certificates, want 2 from the controller-namespace ConfigMap", len(got.CACerts))
	}

	// An explicit namespace still wins.
	pool.Namespace = "cluster-a"
	other := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-keys", Namespace: "cluster-a"},
		Data:       map[string][]byte{"authorized_keys": []byte("ssh-ed25519 AAAAOTHER other@example.com\n")},
	}
	caPool := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nodescale-ca", Namespace: "cluster-a"},
		Data:       map[string]string{"ca-bundle.pem": testCABundle},
	}
	r = bootstrapReconciler(t, secret, other, ca, caPool, installationConfigMap(t, ""))
	got, err = r.effectiveBootstrap(context.Background(), pool)
	if err != nil {
		t.Fatalf("effectiveBootstrap: %v", err)
	}
	if len(got.SSHAuthorizedKeys) != 1 || got.SSHAuthorizedKeys[0] != "ssh-ed25519 AAAAOTHER other@example.com" {
		t.Fatalf("keys = %#v, want the pool namespace's Secret", got.SSHAuthorizedKeys)
	}
}

func TestEffectiveBootstrapReadsSSSDConfigRef(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sssd-config", Namespace: "nodescale-system"},
		Data:       map[string][]byte{"sssd.conf": []byte("[sssd]\nservices = nss, pam\ndomains = MSKMTS\n")},
	}
	r := bootstrapReconciler(t, secret, installationConfigMap(t, ""))
	pool := bootstrapPool(infrav1.BootstrapConfig{
		Timezone:      "Europe/Moscow",
		SSSDConfigRef: &infrav1.ConfigKeyRef{Kind: "Secret", Name: "sssd-config", Key: "sssd.conf"},
		SudoersGroups: []string{"0000-dl-unixauth-l2paas"},
		AccessGroups:  []string{"unixmws"},
	})
	pool.Namespace = ""
	got, err := r.effectiveBootstrap(context.Background(), pool)
	if err != nil {
		t.Fatalf("effectiveBootstrap: %v", err)
	}
	if got.Timezone != "Europe/Moscow" || !strings.Contains(got.SSSDConfig, "domains = MSKMTS") {
		t.Fatalf("timezone=%q sssd=%q", got.Timezone, got.SSSDConfig)
	}
	if len(got.SudoersGroups) != 1 || len(got.AccessGroups) != 1 {
		t.Fatalf("groups = %v / %v", got.SudoersGroups, got.AccessGroups)
	}

	missing := bootstrapPool(infrav1.BootstrapConfig{
		SSSDConfigRef: &infrav1.ConfigKeyRef{Kind: "Secret", Name: "missing", Key: "sssd.conf"},
	})
	missing.Namespace = ""
	if _, err := r.effectiveBootstrap(context.Background(), missing); err == nil ||
		!strings.Contains(err.Error(), "spec.bootstrap.sssdConfigRef") {
		t.Fatalf("err = %v, want it to name spec.bootstrap.sssdConfigRef", err)
	}
}

func TestValidateGuestUsers(t *testing.T) {
	cases := []struct {
		name  string
		users []infrav1.LocalUserConfig
		want  string
	}{
		{
			name: "valid multiple accounts",
			users: []infrav1.LocalUserConfig{
				{
					Name: "alice", UID: 1002, GID: 1003, Gecos: "cluster admin",
					Shell: "/bin/bash", PasswordHash: "$6$alice$hash",
					SSHAuthorizedKeys: []string{"ssh-ed25519 AAAA-ALICE alice@example.com"},
				},
				{Name: "bob", UID: 1004, GID: 1005},
			},
		},
		{
			name: "zero ids are left to cloud-init",
			users: []infrav1.LocalUserConfig{
				{Name: "alice"},
				{Name: "bob"},
			},
		},
		{
			name:  "empty name",
			users: []infrav1.LocalUserConfig{{Name: ""}},
			want:  "not a valid login name",
		},
		{
			name:  "name with a space",
			users: []infrav1.LocalUserConfig{{Name: "bad name"}},
			want:  "not a valid login name",
		},
		{
			name: "duplicate name",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", UID: 1002, GID: 1003},
				{Name: "alice", UID: 1004, GID: 1005},
			},
			want: "duplicates users[0]",
		},
		{
			name: "negative ids",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", UID: -1},
			},
			want: "uid and gid must not be negative",
		},
		{
			name: "duplicate uid",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", UID: 1002, GID: 1003},
				{Name: "bob", UID: 1002, GID: 1005},
			},
			want: "uid: 1002 duplicates users[0]",
		},
		{
			name: "duplicate gid",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", UID: 1002, GID: 1003},
				{Name: "bob", UID: 1004, GID: 1003},
			},
			want: "gid: 1003 duplicates users[0]",
		},
		{
			name: "gecos with a quote",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", Gecos: `ops "admin"`},
			},
			want: "contains a quote, backslash or newline",
		},
		{
			name: "gecos with a newline",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", Gecos: "ops\nadmin"},
			},
			want: "contains a quote, backslash or newline",
		},
		{
			name: "relative shell",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", Shell: "bash"},
			},
			want: "absolute shell path",
		},
		{
			name: "shell with whitespace",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", Shell: "/bin/bash -c"},
			},
			want: "absolute shell path",
		},
		{
			name: "password hash with whitespace",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", PasswordHash: "$6$hash extra"},
			},
			want: "must not contain whitespace or a single quote",
		},
		{
			name: "password hash with a single quote",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", PasswordHash: "$6$ha'sh"},
			},
			want: "must not contain whitespace or a single quote",
		},
		{
			name: "empty ssh key",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", SSHAuthorizedKeys: []string{"  "}},
			},
			want: "must be one non-empty line",
		},
		{
			name: "ssh key with a newline",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", SSHAuthorizedKeys: []string{"ssh-ed25519 AAAA one\nssh-ed25519 AAAA two"}},
			},
			want: "must be one non-empty line",
		},
		{
			name: "baseline local account",
			users: []infrav1.LocalUserConfig{
				{Name: "alice", UID: 1002, GID: 1003},
				{Name: "local", UID: 1004, GID: 1005},
			},
			want: "spec.bootstrap.users[1].name",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := validateGuestUsers(tc.users)
			if tc.want == "" {
				if got != "" {
					t.Fatalf("unexpected rejection: %s", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want a message containing %q", got, tc.want)
			}
		})
	}
}

// The worker image ships "local". A profile must never declare it as either
// the legacy account or one of users: the controller would create or manage
// the baseline account instead of leaving it to the image.
func TestValidateGuestPolicyRejectsBaselineLocalAccount(t *testing.T) {
	for name, in := range map[string]infrav1.BootstrapConfig{
		"legacy osUser": {OSUser: "local"},
		"users list":    {Users: []infrav1.LocalUserConfig{{Name: "alice"}, {Name: "local"}}},
		"legacy osUser with users list": {
			OSUser: "local",
			Users:  []infrav1.LocalUserConfig{{Name: "alice"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			msg := validateGuestPolicy(in)
			if !strings.Contains(msg, "image baseline account") || !strings.Contains(msg, "must not be managed") {
				t.Fatalf("got %q, want the baseline-account refusal", msg)
			}
		})
	}
}

// effectiveBootstrap resolves the profile's users list as the complete account
// declaration. The legacy account fields and sshAuthorizedKeysRef are ignored
// when users is set, and the primary legacy fields mirror users[0].
func TestEffectiveBootstrapResolvesMultipleUsers(t *testing.T) {
	aliceKeys := []string{
		"ssh-ed25519 AAAA-ALICE alice@example.com",
		"ssh-ed25519 AAAA-ALICE2 alice2@example.com",
	}

	t.Run("users is the complete declaration", func(t *testing.T) {
		r := bootstrapReconciler(t)
		r.BootstrapConfigMap = ""
		pool := bootstrapPool(infrav1.BootstrapConfig{
			OSUser:           "legacy-ignored",
			OSPasswordHash:   "legacy-hash",
			OSUserUID:        9999,
			OSUserGID:        9998,
			OSUserGecos:      "legacy gecos",
			SSHAuthorizedKey: "ssh-ed25519 AAAA-LEGACY legacy@example.com",
			SSHAuthorizedKeysRef: &infrav1.ConfigKeyRef{
				Kind: "Secret", Name: "missing", Key: "authorized_keys",
			},
			Users: []infrav1.LocalUserConfig{
				{
					Name: "alice", UID: 1002, GID: 1003, Gecos: "cluster admin",
					Shell: "/bin/bash", PasswordHash: "$6$alice$hash",
					SSHAuthorizedKeys: aliceKeys,
				},
				{
					Name: "bob", UID: 1004, GID: 1005, Gecos: "deploy user",
					Shell: "/bin/sh", PasswordHash: "$6$bob$hash",
				},
			},
		})

		got, err := r.effectiveBootstrap(context.Background(), pool)
		if err != nil {
			t.Fatalf("effectiveBootstrap: %v", err)
		}
		if len(got.Users) != 2 {
			t.Fatalf("got %d users, want 2: %#v", len(got.Users), got.Users)
		}
		alice := got.Users[0]
		if alice.Name != "alice" || alice.UID != 1002 || alice.GID != 1003 ||
			alice.Gecos != "cluster admin" || alice.Shell != "/bin/bash" ||
			alice.PasswordHash != "$6$alice$hash" || len(alice.SSHAuthorizedKeys) != 2 ||
			alice.SSHAuthorizedKeys[0] != aliceKeys[0] || alice.SSHAuthorizedKeys[1] != aliceKeys[1] {
			t.Fatalf("users[0] = %#v, want alice with pinned ids, shell, hash and both keys", alice)
		}
		bob := got.Users[1]
		if bob.Name != "bob" || bob.UID != 1004 || bob.GID != 1005 ||
			bob.Gecos != "deploy user" || bob.Shell != "/bin/sh" ||
			bob.PasswordHash != "$6$bob$hash" || len(bob.SSHAuthorizedKeys) != 0 {
			t.Fatalf("users[1] = %#v, want bob", bob)
		}
		if got.OSUser != "alice" || got.OSUserUID != 1002 || got.OSUserGID != 1003 ||
			got.OSUserGecos != "cluster admin" || got.OSPasswordHash != "$6$alice$hash" {
			t.Fatalf("legacy primary fields = user=%q uid=%d gid=%d gecos=%q hash=%q, want alice",
				got.OSUser, got.OSUserUID, got.OSUserGID, got.OSUserGecos, got.OSPasswordHash)
		}
		if len(got.SSHAuthorizedKeys) != len(aliceKeys) || got.SSHAuthorizedKeys[0] != aliceKeys[0] || got.SSHAuthorizedKeys[1] != aliceKeys[1] {
			t.Fatalf("SSHAuthorizedKeys = %v, want alice's keys only", got.SSHAuthorizedKeys)
		}
	})

	t.Run("legacy single account still resolves to one user", func(t *testing.T) {
		r := bootstrapReconciler(t)
		r.BootstrapConfigMap = ""
		pool := bootstrapPool(infrav1.BootstrapConfig{
			OSUser:           "ops",
			OSUserUID:        1009,
			OSUserGID:        1010,
			OSUserGecos:      "ops user",
			OSPasswordHash:   "$6$ops$hash",
			SSHAuthorizedKey: "ssh-ed25519 AAAA-OPS ops@example.com",
		})
		got, err := r.effectiveBootstrap(context.Background(), pool)
		if err != nil {
			t.Fatalf("effectiveBootstrap: %v", err)
		}
		if len(got.Users) != 1 {
			t.Fatalf("got %d users, want the legacy account as one user: %#v", len(got.Users), got.Users)
		}
		u := got.Users[0]
		if u.Name != "ops" || u.UID != 1009 || u.GID != 1010 || u.Gecos != "ops user" ||
			u.PasswordHash != "$6$ops$hash" || len(u.SSHAuthorizedKeys) != 1 ||
			u.SSHAuthorizedKeys[0] != "ssh-ed25519 AAAA-OPS ops@example.com" {
			t.Fatalf("legacy user = %#v", u)
		}
		if got.OSUser != "ops" || got.OSUserUID != 1009 || got.OSUserGID != 1010 || got.OSUserGecos != "ops user" {
			t.Fatalf("legacy primary fields = %#v", got)
		}
	})
}

func TestValidateSpecRequiresAnAccountDeclaration(t *testing.T) {
	r := &WorkerPoolReconciler{}
	pool := testPool(1)
	pool.Spec.Bootstrap.OSUser = ""
	if msg := r.validateSpec(pool); !strings.Contains(msg, "osUser or spec.bootstrap.users is required") {
		t.Fatalf("msg = %q, want the account declaration error", msg)
	}

	pool.Spec.Bootstrap.Users = []infrav1.LocalUserConfig{
		{Name: "alice", UID: 1002, GID: 1003},
		{Name: "bob", UID: 1004, GID: 1005},
	}
	if msg := r.validateSpec(pool); msg != "" {
		t.Fatalf("valid users list was rejected: %s", msg)
	}

	pool.Spec.Bootstrap.Users = []infrav1.LocalUserConfig{
		{Name: "alice", UID: 1002, GID: 1003},
		{Name: "alice", UID: 1004, GID: 1005},
	}
	if msg := r.validateSpec(pool); !strings.Contains(msg, "duplicates users[0]") {
		t.Fatalf("msg = %q, want duplicate-name validation", msg)
	}

	pool.Spec.Bootstrap.Users = []infrav1.LocalUserConfig{{Name: "local", UID: 1002, GID: 1003}}
	if msg := r.validateSpec(pool); !strings.Contains(msg, "image baseline account") {
		t.Fatalf("msg = %q, want baseline-local refusal", msg)
	}
}
