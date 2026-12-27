//go:build !linux && !darwin

package gateway

import "errors"

func sendQueue(int) (int, error) { return 0, errors.ErrUnsupported }
