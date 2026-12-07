//go:build !darwin || !cgo

package main

func readFootprint() (footprint, peak uint64, ok bool) { return 0, 0, false }

func setJetsamLimit(uint64) {}

func standInResolved() bool { return false }
