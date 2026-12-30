package mcp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"slices"

	"github.com/go-origo/origo/internal/channel"
)

func (s *Server) handleLine(ctx context.Context, line []byte, ready bool) (resp []byte, initialized bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		return s.handleBatch(ctx, trimmed, nil, ready), false
	}
	req, kind, rerr := decodeMessage(trimmed)
	if rerr != nil {
		return encode(req.ID, nil, rerr), false
	}
	if kind != msgRequest {
		return nil, false
	}
	if req.stateless() {
		resp, _ := s.replyStateless(ctx, req, nil)
		return resp, false
	}
	return s.reply(ctx, req, nil, ready)
}

type stdioLine struct {
	data     []byte
	tooLarge bool
}

func readLineLimited(r *bufio.Reader, limit int) ([]byte, bool, error) {
	var buf []byte
	var tooLarge bool
	for {
		frag, err := r.ReadSlice('\n')
		linePart := frag
		if err == nil {
			linePart = bytes.TrimSuffix(linePart, []byte{'\n'})
		}
		if !tooLarge {
			if len(buf)+len(linePart) > limit {
				tooLarge = true
				buf = nil
			} else if len(linePart) > 0 {
				buf = append(buf, linePart...)
			}
		}
		if err == nil {
			return buf, tooLarge, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) && (len(buf) > 0 || tooLarge) {
				return buf, tooLarge, nil
			}
			return nil, tooLarge, err
		}
	}
}

// Main answers on stdin for "app mcp".
func (s *Server) Main(_ channel.Key, ctx context.Context, args []string) (bool, error) {
	if !slices.Equal(args, []string{"mcp"}) {
		return false, nil
	}
	// A blocked Read can't be interrupted, so it has its own goroutine and Main stops waiting
	// for it when ctx ends; that goroutine ends only when In returns (closed or EOF).
	lines, end := make(chan stdioLine), make(chan error, 1)
	go func() {
		r := bufio.NewReaderSize(s.cfg.In, 64<<10)
		for {
			line, tooLarge, err := readLineLimited(r, maxBody)
			if err != nil {
				if errors.Is(err, io.EOF) {
					err = nil
				}
				end <- err
				return
			}
			select {
			case lines <- stdioLine{data: line, tooLarge: tooLarge}:
			case <-ctx.Done():
				return
			}
		}
	}()
	ready := false
	for {
		select {
		case item := <-lines:
			if item.tooLarge {
				resp := encode(nil, nil, errRequestTooLarge)
				if _, err := s.cfg.Out.Write(append(resp, '\n')); err != nil {
					return true, err
				}
				continue
			}
			line := item.data
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			resp, initialized := s.handleLine(ctx, line, ready)
			ready = ready || initialized
			if resp == nil {
				continue
			}
			if _, err := s.cfg.Out.Write(append(resp, '\n')); err != nil {
				return true, err
			}
		case err := <-end:
			return true, err
		case <-ctx.Done():
			return true, nil
		}
	}
}
