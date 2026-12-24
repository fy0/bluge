//go:build no_usearch

package bluge

import "errors"

const usearchNativeSupported = false

func loadUSearchAPI(_ string) (usearchNativeAPI, error) {
	return nil, errors.New("usearch native backend is disabled by the no_usearch build tag")
}
