package alpine

import "testing"

func TestPathIdentity(t *testing.T) {
	for _, tt := range []struct{ path, name, version, arch string }{
		{"v3.22/main/x86_64/busybox-1.37.0-r12.apk", "busybox", "1.37.0-r12", "x86_64"},
		{"v3.22/main/aarch64/alpine-baselayout-data-3.7.0-r0.apk", "alpine-baselayout-data", "3.7.0-r0", "aarch64"},
		{"edge/community/x86_64/openjdk21-jre-21.0.2_p13-r1.apk", "openjdk21-jre", "21.0.2_p13-r1", "x86_64"},
		{"busybox-1.37.0-r12.apk", "busybox", "1.37.0-r12", ""},
		{"v3.22/main/x86_64/invalid.apk", "", "", ""},
		{"v3.22/main/x86_64/not-an-apk-file", "", "", ""},
	} {
		name, version, arch := PathIdentity(tt.path)
		if name != tt.name || version != tt.version || arch != tt.arch {
			t.Errorf("PathIdentity(%q) = (%q, %q, %q), want (%q, %q, %q)", tt.path, name, version, arch, tt.name, tt.version, tt.arch)
		}
	}
}
