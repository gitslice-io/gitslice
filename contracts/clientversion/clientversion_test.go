package clientversion

import "testing"

func TestFormatAndParseUserAgent(t *testing.T) {
	ua := FormatUserAgent(KindCLI, "v0.4.52", "darwin", "arm64") + " grpc-go/1.71.0"
	got := ParseUserAgent(ua)
	want := Info{Client: KindCLI, Version: "v0.4.52", OS: "darwin", Arch: "arm64"}
	if got != want {
		t.Fatalf("ParseUserAgent(%q) = %+v, want %+v", ua, got, want)
	}

	runnerUA := FormatUserAgent(KindRunner, "0.5.0-rc.1", "linux", "amd64") + " grpc-go/1.71.0"
	got = ParseUserAgent(runnerUA)
	want = Info{Client: KindRunner, Version: "v0.5.0-rc.1", OS: "linux", Arch: "amd64"}
	if got != want {
		t.Fatalf("ParseUserAgent(runner) = %+v, want %+v", got, want)
	}

	devUA := FormatUserAgent(KindMountd, "dev", "linux", "amd64")
	got = ParseUserAgent(devUA)
	want = Info{Client: KindMountd, Version: VersionDev, OS: "linux", Arch: "amd64"}
	if got != want {
		t.Fatalf("ParseUserAgent(dev) = %+v, want %+v", got, want)
	}

	legacy := ParseUserAgent("grpc-go/1.69.0")
	if legacy.Client != KindLegacyGRPC || legacy.Version != VersionLegacy || !legacy.IsCLI() {
		t.Fatalf("ParseUserAgent(legacy) = %+v", legacy)
	}

	web := ParseUserAgent("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)")
	if web.Client != KindWeb || web.IsCLI() {
		t.Fatalf("ParseUserAgent(web) = %+v", web)
	}

	// Cardinality protection: arbitrary garbage versions and platforms collapse.
	weird := ParseUserAgent("gitslice-cli/injected-12345-junk (plan9/mips64)")
	if weird.Client != KindCLI || weird.Version != VersionUnknown || weird.OS != "other" || weird.Arch != "other" {
		t.Fatalf("ParseUserAgent(weird) = %+v", weird)
	}
}

func TestCompareSemver(t *testing.T) {
	cases := []struct {
		a, b string
		want int
		ok   bool
	}{
		{"v0.4.52", "v0.4.52", 0, true},
		{"0.4.52", "v0.4.52", 0, true},
		{"v0.4.51", "v0.4.52", -1, true},
		{"v0.5.0", "v0.4.99", 1, true},
		{"v0.5.0-rc.1", "v0.5.0", -1, true},
		{"v0.5.0-rc.2", "v0.5.0-rc.10", -1, true},
		{"v1.0.0+abc", "v1.0.0", 0, true},
		{"dev", "v0.5.0", 0, false},
		{"v0.5", "v0.5.0", 0, false},
	}
	for _, tc := range cases {
		got, ok := CompareSemver(tc.a, tc.b)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("CompareSemver(%q, %q) = (%d, %v), want (%d, %v)", tc.a, tc.b, got, ok, tc.want, tc.ok)
		}
	}
}
