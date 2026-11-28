//go:build linux || darwin

package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/Danielrp551/claudio/internal/ccpeer"
)

// TestASocketNobodyListensOnMeansNotRunning covers the Unix half of a connector
// that died without cleaning up. On Windows its pipe disappears with it. On
// Unix the socket file can stay behind, and dialling it is refused rather than
// not found, which has to read the same way to a person: not running.
func TestASocketNobodyListensOnMeansNotRunning(t *testing.T) {
	// A short directory of its own, because a socket path has to fit in
	// sun_path and the test temporary directory on macOS does not leave room.
	dir, err := os.MkdirTemp("/tmp", "cl-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "c.sock")

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", sock)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln.Close()
	if _, err := os.Stat(sock); err != nil {
		t.Fatalf("the socket file should outlive its listener for this test: %v", err)
	}

	addr := filepath.Join(dir, AddressFile)
	if err := os.WriteFile(addr, []byte(sock), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	client, err := DialControl(addr, ccpeer.Platform())
	if err != nil {
		t.Fatalf("DialControl: %v", err)
	}
	_, err = client.Call(context.Background(), ControlRequest{Op: ControlStatus})
	if !errors.Is(err, ErrNotRunning) {
		t.Errorf("Call = %v, want ErrNotRunning", err)
	}
}

// TestAMissingAddressMeansNotRunning is the case where the connector never ran
// here, or shut down cleanly and removed its address.
func TestAMissingAddressMeansNotRunning(t *testing.T) {
	_, err := DialControl(filepath.Join(t.TempDir(), AddressFile), ccpeer.Platform())
	if !errors.Is(err, ErrNotRunning) {
		t.Errorf("DialControl = %v, want ErrNotRunning", err)
	}
}
