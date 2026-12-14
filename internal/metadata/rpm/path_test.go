package rpm

import "testing"

func TestPathIdentity(t *testing.T) {
	for _, tt := range []struct{ path, name, version, arch string }{
		{"releases/39/Everything/x86_64/os/Packages/n/nginx-1.24.0-1.fc39.x86_64.rpm", "nginx", "1.24.0-1.fc39", "x86_64"},
		{"Packages/kernel-core-6.5.5-200.fc38.x86_64.rpm", "kernel-core", "6.5.5-200.fc38", "x86_64"},
		{"updates/39/Everything/aarch64/Packages/g/git-2.42.0-1.fc39.aarch64.rpm", "git", "2.42.0-1.fc39", "aarch64"},
		{"vim-enhanced-9.0.1000-1.fc38.noarch.rpm", "vim-enhanced", "9.0.1000-1.fc38", "noarch"},
		{"invalid.rpm", "", "", ""},
		{"not-an-rpm-file", "", "", ""},
	} {
		name, version, arch := PathIdentity(tt.path)
		if name != tt.name || version != tt.version || arch != tt.arch {
			t.Errorf("PathIdentity(%q) = (%q, %q, %q), want (%q, %q, %q)", tt.path, name, version, arch, tt.name, tt.version, tt.arch)
		}
	}
}
