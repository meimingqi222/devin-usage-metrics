//go:build !windows

package quota

import "errors"

func dpapiUnprotect(data []byte) ([]byte, error) { return nil, errors.New("DPAPI unavailable") }
func dpapiProtect(data []byte) ([]byte, error)   { return nil, errors.New("DPAPI unavailable") }
