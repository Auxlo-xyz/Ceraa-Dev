package operation

import (
	"fmt"
	"regexp"
	"strings"
)

// exitStatusRe matches the exit-status text a shell command's own failure
// carries ("exit status 2"). Timeouts and cancelations do not match and keep
// their own text instead.
var exitStatusRe = regexp.MustCompile(`exit status (\d+)`)

// shellFailureView reshapes a failed command's result around what recovery
// needs: the exit code on its own first line, then the head/tail view the
// shell primitive already captured. The model should not have to dig for the
// code through a wall of build noise, and the noisy middle is already cut by
// the primitive's bounded capture.
func shellFailureView(errText, output string) string {
	var b strings.Builder
	if m := exitStatusRe.FindStringSubmatch(errText); m != nil {
		fmt.Fprintf(&b, "exit code %s: command failed\n", m[1])
	} else {
		fmt.Fprintf(&b, "command failed: %s\n", strings.TrimSpace(errText))
	}
	b.WriteString(strings.TrimRight(output, "\n"))
	return b.String()
}
