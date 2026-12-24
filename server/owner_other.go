//go:build !unix

package main

func matchOwner(dir string, paths ...string) {}
