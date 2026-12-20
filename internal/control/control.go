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

func address(dc, node string) *net.UnixAddr {
	return &net.UnixAddr{Net: "unix", Name: "@yp-agent/" + dc + "/" + node}
}

const maxTime = 15 * time.Second

// Listen opens the socket of the agent of a node.
func Listen(dc, node string) (*net.UnixListener, error) {
	return net.ListenUnix("unix", address(dc, node))
}

// Serve answers commands until l is closed. Only root and the user that the
// agent runs as may give any.
func Serve(l *net.UnixListener, commands map[string]func(context.Context) error) {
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

func answer(c *net.UnixConn, commands map[string]func(context.Context) error) string {
	uid, err := peer(c)
	if err != nil {
		return err.Error()
	}
	if !allowed(uid, os.Geteuid()) {
		return "only root and the agent's own user may do this"
	}
	line, err := bufio.NewReader(io.LimitReader(c, 100)).ReadString('\n')
	if err != nil {
		return err.Error()
	}
	f := commands[strings.TrimSpace(line)]
	if f == nil {
		return "the agent does not know this command"
	}
	ctx, cancel := context.WithTimeout(context.Background(), maxTime-time.Second)
	defer cancel()
	if err := f(ctx); err != nil {
		return strings.ReplaceAll(err.Error(), "\n", "; ")
	}
	return "ok"
}

func allowed(uid, own int) bool { return uid == 0 || uid == own }

// Send gives the agent of a node a command, and waits until it is done.
func Send(dc, node, command string) error {
	c, err := net.DialUnix("unix", nil, address(dc, node))
	if err != nil {
		return fmt.Errorf("no agent is running here for node %s of %s", node, dc)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(maxTime))
	fmt.Fprintln(c, command)
	s, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return fmt.Errorf("the agent did not answer: %w", err)
	}
	if s = strings.TrimSpace(s); s != "ok" {
		return errors.New(s)
	}
	return nil
}
