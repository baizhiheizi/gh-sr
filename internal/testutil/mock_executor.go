// Package testutil provides shared helpers for tests across gh-sr packages.
package testutil

import "sync"

// MockExecutor implements host.Executor for tests (see Run/Upload/Close below).
// It is safe for concurrent use: Manager.Start launches instances in
// parallel goroutines over one executor, and -race runs in CI pin that.
type MockExecutor struct {
	Output    string
	RunErr    error
	UploadErr error
	CloseErr  error

	RunFn     func(cmd string) (string, error)
	Responses []string

	mu      sync.Mutex
	respIdx int
	Calls   []string

	UploadCalled bool
	LastUpload   struct {
		Local, Remote string
	}
}

func (m *MockExecutor) Run(cmd string) (string, error) {
	m.mu.Lock()
	m.Calls = append(m.Calls, cmd)
	runFn := m.RunFn
	runErr := m.RunErr
	output := ""
	if runFn == nil && runErr == nil {
		if len(m.Responses) > 0 {
			if m.respIdx < len(m.Responses) {
				output = m.Responses[m.respIdx]
				m.respIdx++
			}
			m.mu.Unlock()
			return output, nil
		}
		output = m.Output
	}
	m.mu.Unlock()
	if runFn != nil {
		return runFn(cmd)
	}
	if runErr != nil {
		return "", runErr
	}
	return output, nil
}

func (m *MockExecutor) Upload(localPath, remotePath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.UploadCalled = true
	m.LastUpload.Local = localPath
	m.LastUpload.Remote = remotePath
	return m.UploadErr
}

func (m *MockExecutor) Close() error {
	return m.CloseErr
}
