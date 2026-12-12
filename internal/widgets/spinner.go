package widgets

import "time"

// SpinnerFrames are the braille cycle shown while work is in flight; every
// frame is one terminal column wide in both width rules.
var SpinnerFrames = []rune{'⠋', '⠙', '⠹', '⠸', '⠼', '⠴', '⠦', '⠧', '⠇', '⠏'}

// SpinnerInterval is how long each frame stays on screen.
const SpinnerInterval = 100 * time.Millisecond

// SpinnerRune returns the frame for an elapsed loading duration.
func SpinnerRune(elapsed time.Duration) rune {
	if elapsed < 0 {
		elapsed = 0
	}
	return SpinnerFrames[int(elapsed/SpinnerInterval)%len(SpinnerFrames)]
}

// SpinnerRuneAt returns the frame for a wall-clock instant, so independently
// drawn indicators (dialog row, status segment) stay in phase.
func SpinnerRuneAt(now time.Time) rune {
	return SpinnerFrames[int(now.UnixMilli()/SpinnerInterval.Milliseconds())%len(SpinnerFrames)]
}
