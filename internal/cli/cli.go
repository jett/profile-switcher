// Package cli holds small helpers shared by the two commands.
package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// Parse parses flags, allowing them to appear after positional arguments
// (e.g. `sync acme --apply`). It returns the positional arguments.
func Parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// Prompter reads answers from stdin and writes prompts to stderr (stdout is
// reserved for command output). Prompts are interrupted when ctx is cancelled
// (Ctrl-C), even while waiting for input.
type Prompter struct {
	ctx   context.Context
	lines chan line
	eof   bool
}

type line struct {
	text string
	err  error
}

// NewPrompter reads from stdin until ctx is cancelled.
func NewPrompter(ctx context.Context) *Prompter {
	p := &Prompter{ctx: ctx, lines: make(chan line)}
	go func() {
		r := bufio.NewReader(os.Stdin)
		for {
			text, err := r.ReadString('\n')
			select {
			case p.lines <- line{text, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return p
}

var (
	// ErrNoInput is returned when stdin is closed.
	ErrNoInput = errors.New("no input")
	// ErrInterrupted is returned when a prompt is cancelled with Ctrl-C.
	ErrInterrupted = errors.New("interrupted")
)

// Ask prints prompt and returns the trimmed answer.
func (p *Prompter) Ask(format string, args ...any) (string, error) {
	fmt.Fprintf(os.Stderr, format, args...)
	if p.eof {
		return "", ErrNoInput
	}
	select {
	case <-p.ctx.Done():
		fmt.Fprintln(os.Stderr)
		return "", ErrInterrupted
	case l := <-p.lines:
		text := strings.TrimSpace(l.text)
		if l.err != nil {
			p.eof = true // the reader goroutine has exited
			if text == "" || !errors.Is(l.err, io.EOF) {
				return "", ErrNoInput
			}
		}
		return text, nil
	}
}

// Require asks until a non-empty answer is given.
func (p *Prompter) Require(label string) (string, error) {
	for {
		v, err := p.Ask("%s: ", label)
		if errors.Is(err, ErrInterrupted) {
			return "", err
		}
		if err != nil {
			return "", fmt.Errorf("%s is required", label)
		}
		if v != "" {
			return v, nil
		}
	}
}

// Logf writes a line to stderr.
func Logf(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }
