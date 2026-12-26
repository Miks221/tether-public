//go:build !darwin

package featureop

import "errors"

func cloneFile(src, dst string) error {
	return errors.New("featureop: clonefile unavailable")
}
