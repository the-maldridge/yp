// Package control lets commands on a host talk to the agent there. It uses a
// socket in Linux's abstract namespace, which needs no file and so no
// directory that the agent may write to.
package control

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"
)

// prefix starts the name of every agent's socket, which goes on with its DC
// and node.
const prefix = "yp-agent/"

func address(dc, node string) *net.UnixAddr {
	return &net.UnixAddr{Net: "unix", Name: "@" + prefix + dc + "/" + node}
}

const maxTime = 15 * time.Second

// Listen opens the socket of the agent of a node.
func Listen(dc, node string) (*net.UnixListener, error) {
	return net.ListenUnix("unix", address(dc, node))
}

// Command carries out a command, given the words that followed its name.
type Command func(ctx context.Context, args []string) error

// maxLine is the longest command line accepted.
const maxLine = 4096

// Serve answers commands until l is closed. Only root and the user that the
// agent runs as may give any.
func Serve(l *net.UnixListener, commands map[string]Command) {
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go func() {
			defer c.Close()
			c.SetDeadline(time.Now().Add(maxTime))
			fmt.Fprintln(c, answer(c, commands))
		}()
	}
}

func answer(c *net.UnixConn, commands map[string]Command) string {
	uid, err := peer(c)
	if err != nil {
		return err.Error()
	}
	if !allowed(uid, os.Geteuid()) {
		return "only root and the agent's own user may do this"
	}
	line, err := bufio.NewReader(io.LimitReader(c, maxLine)).ReadString('\n')
	if err != nil {
		return "the command is too long or was cut short"
	}
	words := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
	f := commands[words[0]]
	if f == nil {
		return "the agent does not know this command"
	}
	ctx, cancel := context.WithTimeout(context.Background(), maxTime-time.Second)
	defer cancel()
	if err := f(ctx, words[1:]); err != nil {
		return strings.ReplaceAll(err.Error(), "\n", "; ")
	}
	return "ok"
}

func allowed(uid, own int) bool { return uid == 0 || uid == own }

// Send gives the agent of a node a command, and waits until it is done. Its
// words may contain neither tabs nor line breaks.
func Send(dc, node string, command ...string) error {
	for _, w := range command {
		if strings.ContainsAny(w, "\t\r\n") {
			return fmt.Errorf("%q has a tab or line break", w)
		}
	}
	c, err := net.DialUnix("unix", nil, address(dc, node))
	if err != nil {
		return fmt.Errorf("no agent is running here for node %s of %s", node, dc)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(maxTime))
	fmt.Fprintln(c, strings.Join(command, "\t"))
	s, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return fmt.Errorf("the agent did not answer: %w", err)
	}
	if s = strings.TrimSpace(s); s != "ok" {
		return errors.New(s)
	}
	return nil
}
