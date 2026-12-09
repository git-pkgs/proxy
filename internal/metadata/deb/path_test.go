package deb

import "testing"

func TestPathIdentity(t *testing.T) {
	for _, tt := range []struct{ path, name, version, arch string }{
		{"pool/main/n/nginx/nginx_1.18.0-6_amd64.deb", "nginx", "1.18.0-6", "amd64"},
		{"pool/main/libn/libncurses/libncurses6_6.2-1_amd64.deb", "libncurses6", "6.2-1", "amd64"},
		{"pool/contrib/v/virtualbox/virtualbox_6.1.38-1_amd64.deb", "virtualbox", "6.1.38-1", "amd64"},
		{"pool/main/g/git/git_2.39.2-1_arm64.deb", "git", "2.39.2-1", "arm64"},
		{
			"pool/universe/n/nmap/nmap_7.91+dfsg1+really7.80+dfsg1-2ubuntu0.1_amd64.deb",
			"nmap", "7.91+dfsg1+really7.80+dfsg1-2ubuntu0.1", "amd64",
		},
		{"pool/main/o/openssl/openssl_3.0.2-0ubuntu1.15~build1_amd64.deb", "openssl", "3.0.2-0ubuntu1.15~build1", "amd64"},
		{"nginx_1.18.0-6_amd64.deb", "nginx", "1.18.0-6", "amd64"},
		{"invalid/path", "", "", ""},
		{"pool/main/n/nginx/nginx.deb", "", "", ""},
	} {
		name, version, arch := PathIdentity(tt.path)
		if name != tt.name || version != tt.version || arch != tt.arch {
			t.Errorf("PathIdentity(%q) = (%q, %q, %q), want (%q, %q, %q)", tt.path, name, version, arch, tt.name, tt.version, tt.arch)
		}
	}
}
