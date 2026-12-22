package driver

import (
	"io"
	"sync"

	cos "github.com/tencentyun/cos-go-sdk-v5"
)

// TransferProgress describes the transfer of a single COS object. Total is -1
// when the size is unknown. Transferred counts logical bytes, excluding retries.
// Done marks the last update and Err reports whether the object failed to upload
// or to be verified and saved locally. Directory markers do not emit updates.
type TransferProgress struct {
	Key         string
	Transferred int64
	Total       int64
	Done        bool
	Err         error
}

// ProgressFunc observes transfer progress. Calls within one transfer operation
// are serialized, but may occur on the HTTP transport goroutine. It should return
// promptly and must not wait for the transfer itself to finish.
type ProgressFunc func(TransferProgress)

type transferMeter struct {
	mu     sync.Mutex
	update ProgressFunc
	state  TransferProgress
}

func startTransfer(update ProgressFunc, key string, total int64) *transferMeter {
	if update == nil {
		return nil
	}
	m := &transferMeter{update: update, state: TransferProgress{Key: key, Total: total}}
	update(m.state)
	return m
}

func (m *transferMeter) report(transferred int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.state.Done && transferred > m.state.Transferred {
		m.state.Transferred = transferred
		m.update(m.state)
	}
}

func (m *transferMeter) setTotal(total int64) {
	if m == nil || total < 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Total = total
	m.update(m.state)
}

func (m *transferMeter) finish(err error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// A transport can still be unwinding a request-body read on failure.
	// Once Done is sent, discard any such late events.
	m.state.Done, m.state.Err = true, err
	if err == nil && m.state.Total < 0 {
		m.state.Total = m.state.Transferred
	}
	m.update(m.state)
}

func (m *transferMeter) uploadListener() cos.ProgressListener {
	if m == nil {
		return nil
	}
	return &uploadProgress{meter: m}
}

type uploadProgress struct {
	meter *transferMeter
	// Per-request stream high-water mark, protected by meter.mu. The SDK
	// restarts ConsumedBytes on each retry of the same part.
	consumed int64
}

func (p *uploadProgress) ProgressChangedCallback(event *cos.ProgressEvent) {
	if event.EventType != cos.ProgressDataEvent {
		return
	}
	m := p.meter
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.state.Done && event.ConsumedBytes > p.consumed {
		m.state.Transferred += event.ConsumedBytes - p.consumed
		p.consumed = event.ConsumedBytes
		m.update(m.state)
	}
}

type progressWriter struct {
	io.Writer
	meter *transferMeter
	bytes int64
}

func (w *progressWriter) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	if n > 0 {
		w.bytes += int64(n)
		w.meter.report(w.bytes)
	}
	return n, err
}
