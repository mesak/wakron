// Package api is the control socket: one JSON request and one JSON reply per line.
package api

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"

	"wakron/internal/engine"
)

type Request struct {
	ID     string        `json:"id"`
	Method string        `json:"method"`
	Params engine.Params `json:"params"`
}

type Response struct {
	ID     string      `json:"id"`
	Result any         `json:"result,omitempty"`
	Error  *engine.Err `json:"error,omitempty"`
}

const maxLine = 1 << 20

func Listen(path string) (net.Listener, error) {
	os.Remove(path) // safe: the caller holds the instance lock
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	return l, os.Chmod(path, 0o660)
}

func Serve(l net.Listener, e *engine.Engine, load func() (*engine.Config, error)) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			sc := bufio.NewScanner(c)
			sc.Buffer(make([]byte, 64<<10), maxLine)
			enc := json.NewEncoder(c)
			enc.SetEscapeHTML(false)
			for sc.Scan() {
				var q Request
				var res Response
				if err := json.Unmarshal(sc.Bytes(), &q); err != nil {
					res.Error = &engine.Err{Code: "REQUEST_INVALID", Message: "each line must be one JSON request"}
				} else {
					res.ID = q.ID
					v, err := e.Call(q.Method, q.Params, load)
					var ee *engine.Err
					if errors.As(err, &ee) {
						res.Error = ee
					} else if err != nil {
						res.Error = &engine.Err{Code: "INTERNAL", Message: err.Error()}
					} else {
						res.Result = v
					}
				}
				if enc.Encode(res) != nil {
					return
				}
			}
			if errors.Is(sc.Err(), bufio.ErrTooLong) {
				enc.Encode(Response{Error: &engine.Err{Code: "REQUEST_INVALID", Message: "a request is limited to 1 MiB"}})
				io.Copy(io.Discard, io.LimitReader(c, 64*maxLine)) // closing earlier would discard the answer
			}
		}()
	}
}

func Call(sock, method string, p engine.Params) (json.RawMessage, *engine.Err, error) {
	c, err := net.Dial("unix", sock)
	if err != nil {
		return nil, nil, err
	}
	defer c.Close()
	if err := json.NewEncoder(c).Encode(Request{"1", method, p}); err != nil {
		return nil, nil, err
	}
	var r struct {
		Result json.RawMessage
		Error  *engine.Err
	}
	err = json.NewDecoder(c).Decode(&r)
	return r.Result, r.Error, err
}
