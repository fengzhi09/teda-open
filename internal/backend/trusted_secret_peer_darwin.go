//go:build darwin

package backend

import (
	"errors"
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func validateTrustedSecretOwner(fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("无法核验本机受信凭据通道文件归属")
	}
	if st.Uid != uint32(os.Geteuid()) {
		return errors.New("本机受信凭据配置或管道文件不属于当前用户")
	}
	return nil
}

func validateAndAdoptTrustedSecretFD(fd int) (*net.UnixConn, error) {
	if fd < 3 {
		return nil, errors.New("受信凭据管道文件描述符必须 >= 3")
	}
	sockType, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil || sockType != unix.SOCK_STREAM {
		return nil, errors.New("受信凭据管道必须是 SOCK_STREAM 套接字")
	}
	unix.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "trusted-secret-fd")
	if f == nil {
		return nil, errors.New("无法接管受信凭据管道文件描述符")
	}
	conn, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return nil, errors.New("无法基于已连接文件描述符建立受信凭据管道")
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("受信凭据管道必须是 Unix 域流连接")
	}
	return uc, nil
}

func verifyTrustedSecretPeer(conn *net.UnixConn, expectedPID int) (uint32, int, error) {
	if conn == nil {
		return 0, 0, errors.New("受信凭据管道连接为空")
	}
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return 0, 0, errors.New("无法检查受信凭据管道对端身份")
	}
	var (
		xucred   *unix.Xucred
		peerPID  int
		peerErr  error
		pidErr   error
		sockType int
	)
	if ctrlErr := rawConn.Control(func(fd uintptr) {
		sockType, peerErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_TYPE)
		if peerErr != nil {
			return
		}
		xucred, peerErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		if peerErr != nil {
			return
		}
		peerPID, pidErr = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	}); ctrlErr != nil || peerErr != nil || sockType != unix.SOCK_STREAM || xucred == nil {
		return 0, 0, errors.New("受信凭据管道内核对端身份校验失败")
	}
	if xucred.Uid != uint32(os.Geteuid()) {
		return 0, 0, errors.New("受信凭据接收进程与当前宿主用户不一致")
	}
	if expectedPID > 0 {
		if pidErr != nil || peerPID != expectedPID {
			return 0, 0, errors.New("受信凭据接收进程 PID 与配置固定值不一致")
		}
	}
	return xucred.Uid, peerPID, nil
}
