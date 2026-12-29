//go:build !linux

package execution

type boxlitePublication struct{}

func (*boxlitePublication) exchanged() bool { return false }

func prepareBoxLitePublication(_, _ string) (*boxlitePublication, error) {
	return nil, ErrCapabilityUnavailable
}

func publishBoxLiteCandidate(_, _ string) error {
	return ErrCapabilityUnavailable
}
