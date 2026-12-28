//go:build !unix

package main

func describeOwner(path string) string { return "owner unknown" }
