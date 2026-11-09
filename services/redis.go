package services

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"
)

// A minimal RESP2 client: just enough for GET and EVAL, so the server does not
// pull in a Redis dependency for one compare-and-set.

type redisConn struct {
	c  net.Conn
	rd *bufio.Reader
	wr *bufio.Writer
}

type redisPool struct {
	addr  string
	conns chan *redisConn
}

func newRedisPool(addr string, size int) *redisPool {
	return &redisPool{addr: addr, conns: make(chan *redisConn, size)}
}

func (p *redisPool) get() (*redisConn, error) {
	select {
	case c := <-p.conns:
		return c, nil
	default:
	}
	c, err := net.DialTimeout("tcp", p.addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	return &redisConn{c: c, rd: bufio.NewReader(c), wr: bufio.NewWriter(c)}, nil
}

func (p *redisPool) put(c *redisConn) {
	select {
	case p.conns <- c:
	default:
		c.c.Close()
	}
}

type redisError string

func (e redisError) Error() string { return "redis: " + string(e) }

// do sends one command and returns string, int64, nil or []any.
func (p *redisPool) do(args ...string) (any, error) {
	c, err := p.get()
	if err != nil {
		return nil, err
	}
	_ = c.c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c.wr, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(c.wr, "$%d\r\n%s\r\n", len(a), a)
	}
	if err := c.wr.Flush(); err != nil {
		c.c.Close()
		return nil, err
	}
	v, err := readRESP(c.rd)
	var re redisError
	if err != nil && !errors.As(err, &re) {
		c.c.Close()
		return nil, err
	}
	p.put(c)
	return v, err
}

func readRESP(rd *bufio.Reader) (any, error) {
	line, err := rd.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 {
		return nil, fmt.Errorf("redis: short reply %q", line)
	}
	body := line[1 : len(line)-2]
	switch line[0] {
	case '+':
		return body, nil
	case '-':
		return nil, redisError(body)
	case ':':
		return strconv.ParseInt(body, 10, 64)
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		buf := make([]byte, n+2)
		if _, err := ioReadFull(rd, buf); err != nil {
			return nil, err
		}
		return string(buf[:n]), nil
	case '*':
		n, err := strconv.Atoi(body)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		out := make([]any, n)
		for i := range out {
			if out[i], err = readRESP(rd); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("redis: unknown reply type %q", line[0])
}

func ioReadFull(rd *bufio.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := rd.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
