package backup

import (
	"fmt"
	"strings"
)

const (
	// maxRunError bounds the length of a run's error in bytes. It is the body
	// of the failure ping and what `rdb health` prints, of which Docker keeps
	// 4096 bytes; the rest is room for what they add. The full errors are in
	// the log.
	maxRunError = 3000

	// minErrorShare is how much of each container's error is kept however
	// many there are.
	minErrorShare = 200
)

// runError is the outcome of a run in which containers were not backed up,
// or not completely. There is one error for each of them.
type runError []error

func (e runError) Unwrap() []error { return e }

// Error starts with the number of containers and then names as many causes as
// fit, on a single line.
func (e runError) Error() string {
	msg := fmt.Sprintf("%d container backup(s) failed", len(e))
	// Leaves room for the text around the causes.
	share := max((maxRunError-100)/len(e)-len("; "), minErrorShare)
	for i, err := range e {
		cause := abbreviate(singleLine(err.Error()), share)
		if len(msg)+len(cause) > maxRunError {
			return fmt.Sprintf("%s; and %d more, see the log", msg, len(e)-i)
		}
		if i == 0 {
			msg += ": " + cause
		} else {
			msg += "; " + cause
		}
	}
	return msg
}

// singleLine joins the lines of a message, such as those of errors.Join.
func singleLine(s string) string {
	var lines []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "; ")
}

// abbreviate shortens s to at most limit bytes by cutting out the middle. The
// start says what failed, and a command's last output usually says why.
func abbreviate(s string, limit int) string {
	const gap = " [...] "
	if len(s) <= limit {
		return s
	}
	keep := limit - len(gap)
	head := keep * 2 / 3
	tail := keep - head
	// A character cut in half is dropped.
	return strings.ToValidUTF8(s[:head], "") + gap + strings.ToValidUTF8(s[len(s)-tail:], "")
}
