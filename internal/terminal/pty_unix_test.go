//go:build linux || darwin

package terminal

// WaitDone gibt einen Kanal zurück, der geschlossen wird, sobald der Kindprozess beendet wurde.
func (p *terminalPTY) WaitDone() <-chan struct{} {
	if p == nil || p.waitDone == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return p.waitDone
}
