//go:build !linux

package main

import "errors"

func watchParent(int) error { return errors.New("tunnel management requires Linux") }
