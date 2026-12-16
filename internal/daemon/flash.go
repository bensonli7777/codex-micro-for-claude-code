package daemon

import (
	"context"
	"time"
)

// A press of approve, deny or archive flashes the pad in that action's
// color: the ring around its case and the backlight under its keys light
// for a moment, then go dark again, as the ChatGPT app leaves them. The
// agent keys go on showing their sessions.

// flashFor is how long a flash shows once the pad has it.
const flashFor = 400 * time.Millisecond

// flashColors is the color each action flashes, by its name in config.toml.
var flashColors = map[string]int{
	"approve": 0x00FF4C, // green, as the check key
	"deny":    0xFF0033, // red, as the cross
	"archive": 0xFFB300, // amber, as the lightning key it is usually on
}

// zone is one lighting zone of v.oai.rgbcfg. Unlike v.oai.thstatus, this
// method takes its field names abbreviated, as the vendor's own kit sends
// them: given the long names it answers ok and leaves the LEDs as they are.
type zone struct {
	Effect     int     `json:"e"`
	Brightness float64 `json:"b"`
	Speed      float64 `json:"s"`
	Magic      float64 `json:"m"`
	Color      int     `json:"c"`
}

// ringLook is v.oai.rgbcfg's params for the ring and the key backlight
// lit in one color, or dark for 0.
func ringLook(color int) map[string]zone {
	z := zone{Effect: effectOff}
	if color != 0 {
		z = zone{Effect: effectSolid, Brightness: 1, Color: color}
	}
	return map[string]zone{"ambient": z, "keys": z}
}

// flash has the pad flash a color. A flash not yet shown gives way to it.
func (d *Daemon) flash(color int) {
	select {
	case <-d.flashes:
	default:
	}
	select {
	case d.flashes <- color:
	default:
	}
}

// flashLoop shows each flash, and turns the ring dark again after it. A
// flash during another shows at once, for its own full time.
func (d *Daemon) flashLoop(ctx context.Context) {
	shown := 0          // the color the ring shows, 0 for dark
	var until time.Time // when it goes dark again
	for {
		var dark <-chan time.Time
		if shown != 0 {
			dark = time.After(time.Until(until))
		}
		want := 0
		select {
		case <-ctx.Done():
			return
		case want = <-d.flashes:
		case <-dark:
		}

		d.mu.Lock()
		device := d.device
		d.mu.Unlock()
		switch {
		case device == nil:
			shown = 0
			continue
		case want == shown:
			until = time.Now().Add(flashFor)
			continue
		}
		if _, err := device.Call("v.oai.rgbcfg", ringLook(want), callFor); err != nil {
			d.log.Println("flash failed:", err)
			// Left lit, it goes dark on the next try.
			until = time.Now().Add(retryAfter)
			continue
		}
		shown, until = want, time.Now().Add(flashFor)
	}
}
