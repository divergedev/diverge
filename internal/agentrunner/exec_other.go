//go:build !unix

package agentrunner

import "os/exec"

func configureCommandProcessGroup(_ *exec.Cmd) {}
