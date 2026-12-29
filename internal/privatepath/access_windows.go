package privatepath

import (
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows 的 FileMode 不表达访问控制列表。只核验实际对象，不改动已有权限。
func Private(path string, info os.FileInfo) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|windows.O_FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	opened, err := f.Stat()
	return err == nil && os.SameFile(info, opened) && PrivateFile(f)
}

func Owned(path string, info os.FileInfo) bool { return Private(path, info) }

// 父目录的继承项会影响新建的凭据，对配置父目录也采用同样的私有约束。
func NoSharedWrite(path string, info os.FileInfo) bool { return Private(path, info) }

func PrivateFile(file *os.File) bool {
	defer runtime.KeepAlive(file)
	h := windows.Handle(file.Fd())
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	var flags uint32
	if windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &flags, nil, 0) != nil || flags&windows.FILE_PERSISTENT_ACLS == 0 {
		return false
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || sd == nil || !sd.IsValid() {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	return err == nil && privateDescriptor(sd, user.User.Sid)
}

func privateDescriptor(sd *windows.SECURITY_DESCRIPTOR, current *windows.SID) bool {
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.Equals(current) {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false
	}
	// 拒绝未知条目以及授予其他普通用户或群组的任何访问权，包括仅向子项继承的权限。
	// 保留 Windows 用户目录通常继承的系统和内置管理员权限。
	userAccess := false
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(dacl, i, &ace) != nil || ace == nil {
			return false
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false
		}
		// SidStart 是变长 SID 的首个 DWORD。GetAce 的指针指向已验证的安全描述符内存。
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		switch {
		case !sid.IsValid():
			return false
		case sid.Equals(current):
			if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE == 0 && ace.Mask != 0 {
				userAccess = true
			}
		case !sid.IsWellKnown(windows.WinLocalSystemSid) && !sid.IsWellKnown(windows.WinBuiltinAdministratorsSid):
			return false
		}
	}
	return userAccess
}
