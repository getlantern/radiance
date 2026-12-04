//go:build !darwin

package main

import "errors"

var errDarwinOnly = errors.New("needs macOS with the iOS simulator")

func cmdBuild([]string) error   { return errDarwinOnly }
func cmdRun([]string) error     { return errDarwinOnly }
func cmdCompare([]string) error { return errDarwinOnly }
func cmdBoot([]string) error    { return errDarwinOnly }
