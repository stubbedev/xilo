package config

import (
	"bytes"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseBytes(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"", 0}, {"0", 0},
		{"1024", 1024},
		{"1KB", 1 << 10}, {"1K", 1 << 10}, {"1KiB", 1 << 10},
		{"1MB", 1 << 20}, {"500GB", 500 << 30}, {"2TB", 2 << 40},
		{"1.5GB", int64(1.5 * float64(1<<30))},
		{" 10 GB ", 10 << 30},
	}
	for _, c := range cases {
		got, err := ParseBytes(c.in)
		if err != nil {
			t.Errorf("ParseBytes(%q) error: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("ParseBytes(%q)=%d want %d", c.in, got, c.want)
		}
	}
	if _, err := ParseBytes("garbage"); err == nil {
		t.Error("expected error for garbage")
	}
	if _, err := ParseBytes("xxGB"); err == nil {
		t.Error("expected error for non-numeric size with unit suffix")
	}
}

func TestTotalBytes(t *testing.T) {
	if got := (Limits{Total: "1GB"}).TotalBytes(); got != 1<<30 {
		t.Fatalf("TotalBytes = %d", got)
	}
	if got := (Limits{Total: "junk"}).TotalBytes(); got != 0 {
		t.Fatalf("TotalBytes(junk) = %d, want 0", got)
	}
}

func TestLoadYAMLFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "xilo.yaml")
	yaml := `
listen: ":9999"
base_url: "https://cache.example.com"
data_dir: "/var/lib/xilo"
admin:
  password: "hunter2"
storage:
  backend: s3
  s3:
    endpoint: "minio.local:9000"
    bucket: "chunks"
    region: "eu-west-1"
    access_key: "ak"
    secret_key: "sk"
    insecure: true
chunking:
  min_size: 1024
  avg_size: 2048
  max_size: 4096
  nar_threshold: 512
compression:
  level: best
gc:
  interval: 12h
  retention: 720h
  grace: 2h
parallelism: 3
upstream_keys: ["cache.nixos.org-1"]
security:
  skip_upload_verify: true
  allow_open_bootstrap: true
limits:
  total: "500GB"
`
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":9999" || c.BaseURL != "https://cache.example.com" || c.DataDir != "/var/lib/xilo" {
		t.Fatalf("core fields: %+v", c)
	}
	if c.Admin.Password != "hunter2" || c.Storage.Backend != "s3" || !c.Storage.S3.Insecure {
		t.Fatalf("admin/storage: %+v", c)
	}
	if c.Storage.S3.Endpoint != "minio.local:9000" || c.Storage.S3.Bucket != "chunks" ||
		c.Storage.S3.AccessKey != "ak" || c.Storage.S3.SecretKey != "sk" {
		t.Fatalf("s3: %+v", c.Storage.S3)
	}
	if c.Chunking.NarThreshold != 512 || c.Compression.Level != "best" || c.Parallelism != 3 {
		t.Fatalf("tuning: %+v", c)
	}
	if c.GC.Grace != "2h" || len(c.UpstreamKeys) != 1 || !c.Security.SkipUploadVerify || !c.Security.AllowOpenBootstrap {
		t.Fatalf("gc/security: %+v", c)
	}
	if c.Limits.TotalBytes() != 500<<30 {
		t.Fatalf("limits: %d", c.Limits.TotalBytes())
	}
}

func TestLoadMalformedYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(path, []byte("listen: [unclosed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestLoadUnreadableFile(t *testing.T) {
	// A directory path fails ReadFile with a non-IsNotExist error.
	if _, err := Load(t.TempDir()); err == nil {
		t.Fatal("expected read error for directory path")
	}
}

func TestValidateBadBackend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "xilo.yaml")
	if err := os.WriteFile(path, []byte("storage:\n  backend: bogus\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected invalid backend error")
	}
}

func TestBaseURLGivesTheKeyHost(t *testing.T) {
	for raw, want := range map[string]string{
		"https://xilos.dev":               "xilos.dev",
		"https://cache.example.com:8443/": "cache.example.com",
		"http://localhost:8080":           "localhost",
		"https://[::1]:8080":              "::1",
	} {
		t.Setenv("XILO_BASE_URL", raw)
		c, err := Load("")
		if err != nil {
			t.Fatalf("Load(base_url=%q): %v", raw, err)
		}
		if c.KeyHost() != want {
			t.Errorf("base_url %q: KeyHost = %q, want %q", raw, c.KeyHost(), want)
		}
	}
}

func TestValidateRejectsABaseURLWithoutHost(t *testing.T) {
	for _, raw := range []string{"xilos.dev", "ftp://xilos.dev", "https://", "https://%zz"} {
		t.Setenv("XILO_BASE_URL", raw)
		if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "base_url") {
			t.Errorf("base_url %q: err = %v, want a base_url error", raw, err)
		}
	}
}

func TestEnvOverrides(t *testing.T) {
	t.Setenv("XILO_ADMIN_PASSWORD", "envpw")
	t.Setenv("XILO_S3_ACCESS_KEY", "envak")
	t.Setenv("XILO_S3_SECRET_KEY", "envsk")
	t.Setenv("XILO_BASE_URL", "https://env.example.com")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Admin.Password != "envpw" || c.Storage.S3.AccessKey != "envak" || c.Storage.S3.SecretKey != "envsk" {
		t.Fatalf("env secrets: %+v", c)
	}
	if c.BaseURL != "https://env.example.com" {
		t.Fatalf("base url = %q", c.BaseURL)
	}
}

func TestS3InsecureEnv(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{{"1", true}, {"true", true}, {"false", false}, {"", false}} {
		t.Setenv("XILO_S3_INSECURE", tc.val)
		c, err := Load("")
		if err != nil {
			t.Fatal(err)
		}
		if c.Storage.S3.Insecure != tc.want {
			t.Fatalf("XILO_S3_INSECURE=%q → %v, want %v", tc.val, c.Storage.S3.Insecure, tc.want)
		}
	}
}

func TestEnvBucketDoesNotOverrideExplicitBackend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "xilo.yaml")
	if err := os.WriteFile(path, []byte("storage:\n  backend: local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XILO_S3_BUCKET", "xilo")
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Storage.Backend != "local" {
		t.Fatalf("backend = %q, want local (explicit yaml wins)", c.Storage.Backend)
	}
	if c.Storage.S3.Bucket != "xilo" {
		t.Fatalf("bucket = %q", c.Storage.S3.Bucket)
	}
}

func TestDefaults(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8080" || c.Storage.Backend != "local" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.Storage.Local.Root != filepath.Join("./data", "storage") {
		t.Fatalf("local root = %q", c.Storage.Local.Root)
	}
	if c.BaseURL != "http://localhost:8080" {
		t.Fatalf("base url = %q", c.BaseURL)
	}
}

func TestS3FromEnv(t *testing.T) {
	t.Setenv("XILO_S3_BUCKET", "xilo")
	t.Setenv("XILO_S3_ENDPOINT", "s3.example.com")
	t.Setenv("XILO_S3_REGION", "us-east-1")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	// A bucket from env selects the s3 backend without a config file.
	if c.Storage.Backend != "s3" {
		t.Fatalf("backend = %q, want s3", c.Storage.Backend)
	}
	if c.Storage.S3.Endpoint != "s3.example.com" || c.Storage.S3.Region != "us-east-1" {
		t.Fatalf("s3 config = %+v", c.Storage.S3)
	}
}

func TestEnvBeforeDefaults(t *testing.T) {
	t.Setenv("XILO_DATA_DIR", "/srv/xilo")
	t.Setenv("XILO_LISTEN", ":9000")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	// Derived defaults must build on the env-overridden data dir + listen.
	if c.Storage.Local.Root != filepath.Join("/srv/xilo", "storage") {
		t.Fatalf("local root = %q", c.Storage.Local.Root)
	}
	if c.BaseURL != "http://localhost:9000" {
		t.Fatalf("base url = %q", c.BaseURL)
	}
	if c.DBPath() != filepath.Join("/srv/xilo", "xilo.db") {
		t.Fatalf("db path = %q", c.DBPath())
	}
}

func TestLoggingAndDurabilityValidation(t *testing.T) {
	for _, tc := range []struct{ field, yaml string }{
		{"logging", "logging: loud\n"},
		{"durability", "durability: paranoid\n"},
	} {
		path := filepath.Join(t.TempDir(), "xilo.yaml")
		if err := os.WriteFile(path, []byte(tc.yaml), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Fatalf("invalid %s accepted", tc.field)
		}
	}
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Logging != "full" || c.Durability != "normal" {
		t.Fatalf("defaults: logging=%q durability=%q", c.Logging, c.Durability)
	}
	path := filepath.Join(t.TempDir(), "xilo.yaml")
	os.WriteFile(path, []byte("logging: quiet\ndurability: full\n"), 0o644)
	c, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Logging != "quiet" || c.Durability != "full" {
		t.Fatalf("explicit values: %q %q", c.Logging, c.Durability)
	}
}

// multi_tenant is the old name for self_service. Existing configs must keep
// working after the rename.
func TestMultiTenantAliasesSelfService(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "xilo.yaml")
	if err := os.WriteFile(path, []byte("multi_tenant: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !c.SelfService {
		t.Fatal("multi_tenant: true did not enable self_service")
	}

	if err := os.WriteFile(path, []byte("self_service: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if c, err = Load(path); err != nil || !c.SelfService {
		t.Fatalf("self_service: %v %v", c.SelfService, err)
	}

	if err := os.WriteFile(path, []byte("listen: \":9\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if c, err = Load(path); err != nil || c.SelfService {
		t.Fatalf("default should be off: %v %v", c.SelfService, err)
	}
}

func TestGCPolicyParsesEveryField(t *testing.T) {
	p, err := GC{Interval: "12h", Retention: "0", Grace: "30m", AuditRetention: "", MinFree: "10%"}.Policy()
	if err != nil {
		t.Fatal(err)
	}
	if p.Interval != 12*time.Hour || p.Retention != 0 || p.Grace != 30*time.Minute || p.AuditRetention != 0 {
		t.Fatalf("policy = %+v", p)
	}
	if !p.MinFree.Set() || p.MinFree.Bytes(1000) != 100 {
		t.Fatalf("10%% floor of 1000 bytes = %d", p.MinFree.Bytes(1000))
	}
}

func TestFreeFloorForms(t *testing.T) {
	for _, tc := range []struct {
		in    string
		total uint64
		want  uint64
		set   bool
	}{
		{"", 1000, 0, false},
		{"0", 1000, 0, false},
		{"2.5%", 1000, 25, true},
		{"1KB", 1 << 30, 1024, true},
	} {
		f, err := ParseFreeFloor(tc.in)
		if err != nil {
			t.Fatalf("%q: %v", tc.in, err)
		}
		if f.Set() != tc.set || f.Bytes(tc.total) != tc.want {
			t.Errorf("%q of %d: set=%v bytes=%d, want %v %d", tc.in, tc.total, f.Set(), f.Bytes(tc.total), tc.set, tc.want)
		}
	}
	for _, bad := range []string{"0%", "100%", "-5%", "abc%", "-1G", "lots"} {
		if _, err := ParseFreeFloor(bad); err == nil {
			t.Errorf("%q parsed, want an error", bad)
		}
	}
}

func TestFsckPolicyParses(t *testing.T) {
	p, err := Fsck{Interval: "24h", Content: true, Repair: true}.Policy()
	if err != nil {
		t.Fatal(err)
	}
	if p.Interval != 24*time.Hour || !p.Content || !p.Repair {
		t.Fatalf("parsed %+v", p)
	}
	if off, err := (Fsck{}).Policy(); err != nil || off.Interval != 0 {
		t.Fatalf("unset fsck block parsed to %+v, %v", off, err)
	}
	if _, err := (Fsck{Interval: "soon"}).Policy(); err == nil {
		t.Fatal("a bad fsck.interval parsed")
	}
}

func TestLoadRefusesABadGCField(t *testing.T) {
	for field, val := range map[string]string{"grace": "banana", "retention": "-1h", "interval": "soon", "audit_retention": "1y", "min_free": "half"} {
		path := filepath.Join(t.TempDir(), "xilo.yaml")
		if err := os.WriteFile(path, []byte("gc:\n  "+field+": "+val+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "gc."+field) {
			t.Errorf("gc.%s: %q loaded with err = %v, want an error naming the field", field, val, err)
		}
	}
}

func TestLoadNamedFileMustExist(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "typo.yaml")
	if _, err := Load(missing); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("err = %v, want one naming the missing file", err)
	}
}

func writeYAML(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "xilo.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestUnknownSettingsAreNamedNotFatal(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	if _, err := Load(writeYAML(t, "listen: \":1\"\n")); err != nil || logged.Len() > 0 {
		t.Fatalf("a valid file: %v, logged %q", err, logged.String())
	}
	c, err := Load(writeYAML(t, "listen: \":1\"\ndatabase:\n  slat: hunter2\n"))
	if err != nil || c.Listen != ":1" {
		t.Fatalf("config = %+v, %v", c, err)
	}
	if got := logged.String(); !strings.Contains(got, "slat") || strings.Contains(got, "hunter2") {
		t.Fatalf("logged %q, want the key and not its value", got)
	}
}

func TestDatabaseURLErrorHidesTheValue(t *testing.T) {
	t.Setenv("XILO_DATABASE_URL", "host=db user=x password=SECRET1")
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "database.url") || strings.Contains(err.Error(), "SECRET1") {
		t.Fatalf("err = %v", err)
	}
}

func TestNamedStorageSecretsFromEnv(t *testing.T) {
	t.Setenv("XILO_STORAGE_COLD_TIER_S3_ACCESS_KEY", "envak")
	t.Setenv("XILO_STORAGE_COLD_TIER_S3_SECRET_KEY", "envsk")
	c, err := Load(writeYAML(t, "storages:\n  cold-tier:\n    backend: s3\n    s3: {bucket: b, secret_key: file}\n  other:\n    backend: s3\n    s3: {secret_key: file}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Storages["cold-tier"].S3; got.AccessKey != "envak" || got.SecretKey != "envsk" || got.Bucket != "b" {
		t.Errorf("cold-tier: %+v", got)
	}
	if got := c.Storages["other"].S3; got.AccessKey != "" || got.SecretKey != "file" {
		t.Errorf("other: %+v", got)
	}
	if c.Storage.S3.SecretKey != "" {
		t.Error("a named backend's key reached the primary one")
	}
}

func TestProxyNetworks(t *testing.T) {
	trusts := func(c *Config, ip string) bool {
		return slices.ContainsFunc(c.ProxyNetworks(), func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr(ip)) })
	}
	for _, tc := range []struct {
		yaml           string
		trusted, other []string
	}{
		{
			"",
			[]string{"127.0.0.1", "::1", "10.1.2.3", "172.31.0.1", "192.168.1.1", "169.254.1.1", "fd00::1", "fe80::1"},
			[]string{"203.0.113.1", "172.32.0.1", "2001:db8::1"},
		},
		{
			"trusted_proxies: [\"172.18.0.0/16\", \"127.0.0.1\", \"2001:db8::9/64\"]\n",
			[]string{"172.18.4.4", "127.0.0.1", "2001:db8::1"},
			[]string{"127.0.0.2", "192.168.1.1", "::1"},
		},
	} {
		c, err := Load(writeYAML(t, tc.yaml))
		if err != nil {
			t.Fatal(err)
		}
		for _, ip := range tc.trusted {
			if !trusts(c, ip) {
				t.Errorf("%q does not trust %s", tc.yaml, ip)
			}
		}
		for _, ip := range tc.other {
			if trusts(c, ip) {
				t.Errorf("%q trusts %s", tc.yaml, ip)
			}
		}
	}
	for _, bad := range []string{"proxy.local", "10.0.0.0/33", ""} {
		if _, err := Load(writeYAML(t, "trusted_proxies: [\""+bad+"\"]\n")); err == nil || !strings.Contains(err.Error(), "trusted_proxies") {
			t.Errorf("trusted_proxies %q: %v", bad, err)
		}
	}
}
