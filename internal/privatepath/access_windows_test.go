package privatepath

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 同时验证工作台目录及其凭据文件，避免默认权限误拒绝或仅凭所有者放行共享文件。
func TestPrivateDirectoryAndInheritedCredential(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	for _, tc := range []struct {
		name, extra string
		private     bool
	}{
		{"user", "", true},
		{"system", "(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", true},
		{"shared", "(A;OICI;FR;;;WD)", false},
		{"children-shared", "(A;OICIIO;FR;;;BU)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "workbench")
			name, err := windows.UTF16PtrFromString(dir)
			if err != nil {
				t.Fatal(err)
			}
			sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")" + tc.extra)
			if err != nil {
				t.Fatal(err)
			}
			sa := windows.SecurityAttributes{SecurityDescriptor: sd}
			sa.Length = uint32(unsafe.Sizeof(sa))
			if err := windows.CreateDirectory(name, &sa); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "connection.json")
			if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, item := range []string{dir, path} {
				info, err := os.Lstat(item)
				if err != nil {
					t.Fatal(err)
				}
				if got := Owned(item, info); got != tc.private {
					t.Errorf("Owned(%s) = %t, want %t", item, got, tc.private)
				}
			}
		})
	}
}
