//go:build !unix

package modelrender

import "os/exec"

// killGroup: without process groups, the context kills only the process itself
func killGroup(*exec.Cmd) {}
