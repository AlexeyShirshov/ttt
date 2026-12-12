package widgets

import (
	"testing"
	"time"

	"github.com/eugenioenko/ttt/internal/textwidth"
)

func TestSpinnerFramesAreSingleWidthAndAdvance(t *testing.T) {
	for _, frame := range SpinnerFrames {
		if w := textwidth.String(string(frame)); w != 1 {
			t.Errorf("frame %q has width %d, want 1", string(frame), w)
		}
	}
	if SpinnerRune(0) != SpinnerFrames[0] {
		t.Errorf("elapsed 0 = %q, want first frame %q", string(SpinnerRune(0)), string(SpinnerFrames[0]))
	}
	if SpinnerRune(SpinnerInterval) != SpinnerFrames[1] {
		t.Errorf("elapsed one interval = %q, want second frame %q", string(SpinnerRune(SpinnerInterval)), string(SpinnerFrames[1]))
	}
	if SpinnerRune(SpinnerInterval*10) != SpinnerFrames[0] {
		t.Errorf("elapsed full cycle = %q, want wrap to first frame %q", string(SpinnerRune(SpinnerInterval*10)), string(SpinnerFrames[0]))
	}
	if got, want := SpinnerRuneAt(time.UnixMilli(250)), SpinnerFrames[2]; got != want {
		t.Errorf("at 250ms = %q, want %q", string(got), string(want))
	}
}
