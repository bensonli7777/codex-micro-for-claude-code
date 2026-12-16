package pad

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestPickKeepsToTheChannel(t *testing.T) {
	one := Found{Model: "Creator Micro 2", Transport: "bluetooth", Name: "Creator Micro 2 #1", path: "1"}
	two := Found{Model: "Creator Micro 2", Transport: "bluetooth", Name: "Creator Micro 2 #2", path: "2"}
	usb := Found{Model: "Creator Micro 2", Transport: "usb", Name: "Creator Micro 2", path: "3"}
	for _, c := range []struct {
		found   []Found
		channel int
		want    string
	}{
		{[]Found{one, two}, 0, "1"},
		{[]Found{one, two}, 2, "2"},
		{[]Found{one}, 2, ""},
		{[]Found{one, usb}, 2, "3"},
		{nil, 0, ""},
	} {
		got, ok := Pick(c.found, c.channel)
		if ok != (c.want != "") || got.path != c.want {
			t.Errorf("Pick(%v, %d) = %v, %v; want %q", c.found, c.channel, got, ok, c.want)
		}
	}
}

// oneAtATime is a pad that answers each call after a moment, and notes
// whether a call ever reached it while it was still answering another.
type oneAtATime struct {
	mu         sync.Mutex
	d          *Device
	buf        []byte
	answering  int
	overlapped bool
}

func (p *oneAtATime) write(report []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	objs, rest := splitJSON(append(p.buf, payload(report)...))
	p.buf = append([]byte(nil), rest...)
	for _, obj := range objs {
		var m struct {
			ID int `json:"id"`
		}
		json.Unmarshal(obj, &m)
		if p.answering++; p.answering > 1 {
			p.overlapped = true
		}
		go func() {
			time.Sleep(20 * time.Millisecond)
			p.mu.Lock()
			p.answering--
			p.mu.Unlock()
			for _, r := range frames(fmt.Appendf(nil, `{"id":%d,"result":{"ok":1}}`, m.ID)) {
				p.d.receive(r)
			}
		}()
	}
	return nil
}

func (p *oneAtATime) close() {}

func TestCallsWaitForEachOther(t *testing.T) {
	p := &oneAtATime{}
	d := &Device{conn: p, lost: make(chan struct{}), pending: map[int]chan message{}}
	p.d = d
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := d.Call("v.oai.rgbcfg", map[string]int{"c": 1}, time.Second); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if p.overlapped {
		t.Error("a call went out while the pad still answered another")
	}
}
