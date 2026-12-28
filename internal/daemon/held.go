package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/Danielrp551/claudio/internal/durable"
)

// heldLimit is how many withheld messages are kept.
//
// A gate that fills up silently is a gate that loses messages, and a gate with
// no limit is somewhere a stranger can put unbounded data on your disk. Keeping
// the newest and saying how many were dropped is the honest middle.
const heldLimit = 200

// Held is one message waiting for its recipient to decide.
//
// It is stored unframed, exactly as it arrived. Framing happens at delivery,
// with the level that applies then rather than the one that applied when it was
// held, because the point of holding is that the person had not decided yet.
type Held struct {
	ID       string    `json:"id"`
	At       time.Time `json:"at"`
	Delivery Delivery  `json:"delivery"`
}

// heldStore keeps the messages the hold gate withheld.
//
// It is a file rather than memory because a message somebody has not seen yet
// must survive the connector restarting. Losing it would be the worst of both
// worlds: withheld from the reader and gone before they were asked.
type heldStore struct {
	path string

	mu      sync.Mutex
	Items   []Held `json:"items"`
	Dropped int    `json:"dropped,omitempty"`

	// setAside is where a damaged file was moved when this store was read, and
	// damage what was wrong with it, for the daemon to report.
	setAside string
	damage   string
}

// newHeldStore reads what a previous run held for approval.
func newHeldStore(path string) (*heldStore, error) {
	h := &heldStore{path: path}
	if path == "" {
		return h, nil
	}

	var raw []byte
	err := durable.Retry(func() error {
		var err error
		raw, err = os.ReadFile(path)
		return err
	})
	if errors.Is(err, os.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return nil, fmt.Errorf("daemon: reading held messages: %w", err)
	}
	if err := json.Unmarshal(raw, h); err != nil {
		// A held file that cannot be read is worth reporting and worth starting
		// over from, because refusing to run would take the whole connector down
		// over messages nobody has seen. Starting over must not write over it,
		// though: the next message held would replace it, and whatever it held
		// would be gone for good. So it is moved aside first.
		aside, serr := durable.SetAside(path, time.Now())
		if serr != nil {
			return nil, fmt.Errorf("daemon: the held messages at %s cannot be read (%s) "+
				"and could not be set aside, so the connector does not start, rather than write over it. "+
				"Close whatever has the file open, or move it away yourself, and start the connector again: %w",
				path, durable.Damage(raw), serr)
		}
		return &heldStore{path: path, setAside: aside, damage: durable.Damage(raw)}, nil
	}
	return h, nil
}

// Add withholds a message and returns its identifier.
func (h *heldStore) Add(msg Delivery) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	item := Held{ID: newMessageID()[:12], At: time.Now().UTC(), Delivery: msg}
	h.Items = append(h.Items, item)

	if len(h.Items) > heldLimit {
		h.Dropped += len(h.Items) - heldLimit
		h.Items = h.Items[len(h.Items)-heldLimit:]
	}
	return item.ID, h.persistLocked()
}

// Take removes one message and returns it, so it can be delivered.
func (h *heldStore) Take(id string) (Held, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for i, item := range h.Items {
		if item.ID != id {
			continue
		}
		h.Items = append(h.Items[:i], h.Items[i+1:]...)
		return item, h.persistLocked()
	}
	return Held{}, fmt.Errorf("daemon: nothing is held under %q", id)
}

// List returns what is waiting, oldest first.
func (h *heldStore) List() ([]Held, int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	out := make([]Held, len(h.Items))
	copy(out, h.Items)
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, h.Dropped
}

// persistLocked writes the held messages to disk, flushed, so a power cut does
// not take messages somebody was told are waiting for approval.
//
// A folder that could not be flushed after the rename still leaves the file
// written. Reporting that as a failure would make deliver send the message to
// the waiting queue as well, and it would come back held twice.
func (h *heldStore) persistLocked() error {
	if h.path == "" {
		return nil
	}
	if err := durable.MkdirAll(filepath.Dir(h.path), 0o700); !durable.Written(err) {
		return fmt.Errorf("daemon: creating the state directory: %w", err)
	}

	blob, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return fmt.Errorf("daemon: encoding held messages: %w", err)
	}
	if err := durable.WriteFile(h.path, blob, 0o600); !durable.Written(err) {
		return fmt.Errorf("daemon: writing held messages: %w", err)
	}
	return nil
}
