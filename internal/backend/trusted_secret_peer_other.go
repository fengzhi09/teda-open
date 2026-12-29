//go:build !linux && !darwin && !freebsd

package backend

import (
	"errors"
	"net"
	"os"
)

func validateTrustedSecretOwner(_ os.FileInfo) error {
	return errors.New("当前平台不支持本机私有 Unix 管道受信凭据通道")
}

func validateAndAdoptTrustedSecretFD(_ int) (*net.UnixConn, error) {
	return nil, errors.New("当前平台不支持本机私有 Unix 管道受信凭据通道")
}

func verifyTrustedSecretPeer(_ *net.UnixConn, _ int) (uint32, int, error) {
	return 0, 0, errors.New("当前平台不支持本机私有 Unix 管道受信凭据通道")
}
