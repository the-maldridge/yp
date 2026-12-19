// Command wan stands in for the link between two sites. It forwards TCP,
// delays each direction, and can swallow everything, as a broken link does.
//
// usage: wan DELAY LISTEN=TARGET...
// It reads "cut", "up" and "bytes" from stdin, and exits when that closes.
package main

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	mu    sync.Mutex
	cond  = sync.NewCond(&mu)
	cut   bool
	total atomic.Int64
)

type chunk struct {
	at time.Time
	b  []byte
}

func pass() {
	mu.Lock()
	for cut {
		cond.Wait()
	}
	mu.Unlock()
}

func pipe(dst, src net.Conn, delay time.Duration) {
	q := make(chan chunk, 4096)
	go func() {
		defer close(q)
		for {
			b := make([]byte, 32<<10)
			n, err := src.Read(b)
			if n > 0 {
				q <- chunk{time.Now().Add(delay), b[:n]}
			}
			if err != nil {
				return
			}
		}
	}()
	for c := range q {
		time.Sleep(time.Until(c.at))
		pass()
		total.Add(int64(len(c.b)))
		if _, err := dst.Write(c.b); err != nil {
			break
		}
	}
	pass()
	dst.Close()
	src.Close()
	for range q {
	}
}

func main() {
	delay, err := time.ParseDuration(os.Args[1])
	if err != nil {
		panic(err)
	}
	for _, a := range os.Args[2:] {
		l, t, _ := strings.Cut(a, "=")
		ln, err := net.Listen("tcp", l)
		if err != nil {
			panic(err)
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					panic(err)
				}
				go func() {
					pass()
					d, err := net.Dial("tcp", t)
					if err != nil {
						c.Close()
						return
					}
					go pipe(d, c, delay)
					pipe(c, d, delay)
				}()
			}
		}()
	}
	fmt.Println("READY")
	s := bufio.NewScanner(os.Stdin)
	for s.Scan() {
		switch s.Text() {
		case "cut", "up":
			mu.Lock()
			cut = s.Text() == "cut"
			cond.Broadcast()
			mu.Unlock()
		}
		fmt.Printf("%s %d %d\n", s.Text(), time.Now().UnixNano(), total.Load())
	}
}
