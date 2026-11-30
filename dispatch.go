package main

import (
	"context"
	"encoding/json"
	"runtime"
	"sync"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
)

type dispatchTask struct {
	ctx    context.Context
	reply  jsonrpc2.Replier
	req    jsonrpc2.Request
	cancel context.CancelFunc
	key    string
}

// Dispatch is the transport entry point. The jsonrpc2 read loop calls it
// synchronously, so it must never perform expensive analysis inline. Lifecycle
// messages and notifications stay on the transport thread; requests are
// handled by a small bounded worker pool.
func (s *Server) Dispatch(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	if req.Method() == protocol.MethodCancelRequest {
		var params struct {
			ID json.RawMessage `json:"id"`
		}
		if json.Unmarshal(req.Params(), &params) == nil {
			s.cancelActive(string(params.ID))
		}
		return reply(ctx, nil, nil)
	}

	// Lifecycle requests must not wait behind user work. Notifications are
	// cheap by contract (didOpen only records text and schedules analysis).
	if _, isCall := req.(*jsonrpc2.Call); !isCall ||
		req.Method() == protocol.MethodInitialize ||
		req.Method() == protocol.MethodInitialized ||
		req.Method() == protocol.MethodShutdown ||
		req.Method() == protocol.MethodExit {
		return jsonrpc2.ReplyHandler(s.Handle)(ctx, reply, req)
	}

	s.startDispatcher()
	call := req.(*jsonrpc2.Call)
	keyBytes, _ := json.Marshal(call.ID())
	key := string(keyBytes)
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	s.activeMu.Lock()
	s.active[key] = cancel
	s.activeMu.Unlock()

	task := dispatchTask{ctx: reqCtx, reply: reply, req: req, cancel: cancel, key: key}
	select {
	case s.requestQueue <- task:
		return nil
	default:
		s.activeMu.Lock()
		delete(s.active, key)
		s.activeMu.Unlock()
		cancel()
		return reply(ctx, nil, jsonrpc2.Errorf(-32800, "server busy"))
	}
}

func (s *Server) startDispatcher() {
	s.dispatchOnce.Do(func() {
		if s.requestQueue == nil {
			s.requestQueue = make(chan dispatchTask, 64)
		}
		if s.active == nil {
			s.active = make(map[string]context.CancelFunc)
		}
		workers := runtime.GOMAXPROCS(0)
		if workers > 2 {
			workers = 2
		}
		if workers < 1 {
			workers = 1
		}
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				for task := range s.requestQueue {
					s.runDispatchTask(task)
				}
			}()
		}
	})
}

func (s *Server) runDispatchTask(task dispatchTask) {
	defer func() {
		task.cancel()
		s.activeMu.Lock()
		delete(s.active, task.key)
		s.activeMu.Unlock()
		if r := recover(); r != nil {
			debugf("PANIC in dispatched request %s: %v", task.req.Method(), r)
			_ = task.reply(context.Background(), nil, jsonrpc2.Errorf(-32603, "internal error: %v", r))
		}
	}()
	_ = jsonrpc2.ReplyHandler(s.Handle)(task.ctx, task.reply, task.req)
}

func (s *Server) cancelActive(key string) {
	s.activeMu.Lock()
	cancel := s.active[key]
	s.activeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}
