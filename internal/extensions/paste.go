package extensions

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// PasteCharThreshold ist die Zeichenschwelle für Langtext-Paste-Marker.
	PasteCharThreshold = 1000
	// PasteLineThreshold ist die Zeilenumbruchschwelle für Langtext-Paste-Marker.
	PasteLineThreshold = 10
	// maxClipboardImageBytes begrenzt die gelesene Datenmenge aus Clipboard-Tools und Uploads.
	maxClipboardImageBytes = 32 << 20
)

var (
	pngMagic             = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	errClipboardTooLarge = fmt.Errorf("Zwischenablage überschreitet Maximalgröße (%d MiB)", maxClipboardImageBytes>>20)
)

// PasteExtension verwaltet Langtext-Paste-Marker ([Pasted Nkb]), Clipboard-Bilder
// (<chat>/uploads/<n>.png als [Image]/#2), atomares Löschen und die Expansion nach agent.content.
type PasteExtension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
	Store  *chat.Store
	Agent  *agent.Agent
	UI     *core.UI

	ClipboardImageFunc func(ctx context.Context) ([]byte, error)
	ExecCommandFunc    func(ctx context.Context, name string, args ...string) ([]byte, error)
	OSName             string

	mu             sync.Mutex
	texts          map[string]string
	textToMarker   map[string]string
	images         map[string]string
	attachedImages map[string]bool
	imageCount     int
	fallbackDir    string
}

// NewPasteExtension erzeugt eine konfigurierte PasteExtension.
func NewPasteExtension(cfg *core.Config, hooks *core.HookRegistry, store *chat.Store, ag *agent.Agent, ui *core.UI) *PasteExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &PasteExtension{
		Config:         cfg,
		Hooks:          hooks,
		Store:          store,
		Agent:          ag,
		UI:             ui,
		texts:          make(map[string]string),
		textToMarker:   make(map[string]string),
		images:         make(map[string]string),
		attachedImages: make(map[string]bool),
	}
}

// IsLargePaste meldet, ob text die Langtext-Schwellenwerte (> 1000 Zeichen oder > 10 Zeilenumbrüche) überschreitet.
func IsLargePaste(text string) bool {
	return utf8.RuneCountInString(text) > PasteCharThreshold || strings.Count(text, "\n") > PasteLineThreshold
}

func (p *PasteExtension) ensureMapsLocked() {
	if p.texts == nil {
		p.texts = make(map[string]string)
	}
	if p.textToMarker == nil {
		p.textToMarker = make(map[string]string)
	}
	if p.images == nil {
		p.images = make(map[string]string)
	}
	if p.attachedImages == nil {
		p.attachedImages = make(map[string]bool)
	}
}

// Reset verwirft alle gespeicherten Paste- und Bild-Marker für den aktuellen Chat.
func (p *PasteExtension) Reset() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.texts = make(map[string]string)
	p.textToMarker = make(map[string]string)
	p.images = make(map[string]string)
	p.attachedImages = make(map[string]bool)
	p.imageCount = 0
	p.mu.Unlock()
}

// RegisterTextPaste erzeugt oder wiederverwendet einen stabilen Marker [Pasted Nkb] (bzw. #2, ...).
func (p *PasteExtension) RegisterTextPaste(text string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ensureMapsLocked()

	if existing, ok := p.textToMarker[text]; ok {
		return existing
	}
	kb := max(1, (len(text)+512)/1024)
	base := fmt.Sprintf("[Pasted %dkb]", kb)
	marker := base
	if _, taken := p.texts[marker]; taken {
		for seq := 2; ; seq++ {
			cand := fmt.Sprintf("[Pasted %dkb #%d]", kb, seq)
			if _, exists := p.texts[cand]; !exists {
				marker = cand
				break
			}
		}
	}
	p.texts[marker] = text
	p.textToMarker[text] = marker
	return marker
}

func (p *PasteExtension) execCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	if p != nil && p.ExecCommandFunc != nil {
		return p.ExecCommandFunc(ctx, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, maxClipboardImageBytes+1))
	if len(data) > maxClipboardImageBytes {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		return nil, errClipboardTooLarge
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if waitErr != nil {
		return nil, waitErr
	}
	return data, nil
}

func readFileNoFollowLimited(path string, maxBytes int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errClipboardTooLarge
	}
	return data, nil
}

func isPNGBytes(data []byte) bool {
	return len(data) > len(pngMagic) && bytes.HasPrefix(data, pngMagic)
}

// ClipboardImage liest ein PNG-Bild aus der System-Zwischenablage (wl-paste/xclip bzw. osascript auf macOS).
func (p *PasteExtension) ClipboardImage(ctx context.Context) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if p != nil && p.ClipboardImageFunc != nil {
		return p.ClipboardImageFunc(ctx)
	}

	osName := runtime.GOOS
	if p != nil && strings.TrimSpace(p.OSName) != "" {
		osName = strings.TrimSpace(p.OSName)
	}

	if osName == "darwin" {
		tmp, err := os.CreateTemp("", "s0lite-clip-*.png")
		if err != nil {
			return nil, err
		}
		tmpPath := tmp.Name()
		_ = tmp.Close()
		defer os.Remove(tmpPath)

		script := fmt.Sprintf(
			`try
set f to open for access POSIX file %q with write permission
set eof of f to 0
write (the clipboard as «class PNGf») to f
close access f
on error
try
close access POSIX file %q
end try
error "no png"
end try`, tmpPath, tmpPath)
		out, err := p.execCmd(ctx, "osascript", "-e", script)
		if err != nil {
			if errors.Is(err, errClipboardTooLarge) {
				return nil, err
			}
			return nil, nil
		}
		if isPNGBytes(out) {
			return out, nil
		}
		data, readErr := readFileNoFollowLimited(tmpPath, maxClipboardImageBytes)
		if readErr != nil {
			if errors.Is(readErr, errClipboardTooLarge) {
				return nil, readErr
			}
			return nil, nil
		}
		if isPNGBytes(data) {
			return data, nil
		}
		return nil, nil
	}

	for _, candidate := range []struct {
		bin  string
		args []string
	}{
		{bin: "wl-paste", args: []string{"--type", "image/png"}},
		{bin: "xclip", args: []string{"-selection", "clipboard", "-t", "image/png", "-o"}},
	} {
		out, err := p.execCmd(ctx, candidate.bin, candidate.args...)
		if errors.Is(err, errClipboardTooLarge) {
			return nil, err
		}
		if err == nil && isPNGBytes(out) {
			return out, nil
		}
	}
	return nil, nil
}

func (p *PasteExtension) ensureUploadsDirLocked() (string, error) {
	if p != nil && p.Store != nil {
		dir := filepath.Join(p.Store.Dir(), "uploads")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		return dir, nil
	}
	if p.fallbackDir == "" {
		dir, err := os.MkdirTemp("", "s0lite-uploads-*")
		if err != nil {
			return "", err
		}
		p.fallbackDir = dir
	}
	return p.fallbackDir, nil
}

// SaveClipboardImage liest ein PNG-Bild aus der Zwischenablage, speichert es unter <chat>/uploads/<n>.png
// und liefert den zugehörigen Marker ([Image] bzw. [Image #2], ...) und Dateipfad zurück.
func (p *PasteExtension) SaveClipboardImage(ctx context.Context) (marker, imgPath string, err error) {
	data, err := p.ClipboardImage(ctx)
	if err != nil || len(data) == 0 {
		return "", "", err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.ensureMapsLocked()

	dir, err := p.ensureUploadsDirLocked()
	if err != nil {
		return "", "", err
	}

	n := p.imageCount + 1
	var f *os.File
	for {
		candPath := filepath.Join(dir, fmt.Sprintf("%d.png", n))
		opened, openErr := os.OpenFile(candPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if openErr == nil {
			f = opened
			imgPath = candPath
			break
		}
		if errors.Is(openErr, os.ErrExist) || errors.Is(openErr, syscall.ELOOP) {
			n++
			continue
		}
		return "", "", openErr
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(imgPath)
		return "", "", writeErr
	}
	if closeErr != nil {
		_ = os.Remove(imgPath)
		return "", "", closeErr
	}
	p.imageCount = n

	marker = "[Image]"
	if _, taken := p.images[marker]; taken {
		for seq := 2; ; seq++ {
			cand := fmt.Sprintf("[Image #%d]", seq)
			if _, exists := p.images[cand]; !exists {
				marker = cand
				break
			}
		}
	}
	p.images[marker] = imgPath
	return marker, imgPath, nil
}

// HandlePaste verarbeitet eingefügten Text (oder leeren Paste für Clipboard-Bilder).
func (p *PasteExtension) HandlePaste(ctx context.Context, text string) (string, error) {
	if text == "" {
		marker, _, err := p.SaveClipboardImage(ctx)
		return marker, err
	}
	if IsLargePaste(text) {
		return p.RegisterTextPaste(text), nil
	}
	return text, nil
}

func (p *PasteExtension) knownMarkers() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	markers := make([]string, 0, len(p.texts)+len(p.images))
	for m := range p.texts {
		markers = append(markers, m)
	}
	for m := range p.images {
		markers = append(markers, m)
	}
	return markers
}

// BackspaceMarker löscht einen unmittelbar links vom Cursor stehenden Paste-/Bild-Marker atomar.
func (p *PasteExtension) BackspaceMarker(box *Box) bool {
	if p == nil || box == nil {
		return false
	}
	if _, _, hasSel := box.Selection(); hasSel {
		return false
	}
	markers := p.knownMarkers()
	if len(markers) == 0 {
		return false
	}

	rs := []rune(box.Text)
	if box.Pos <= 0 || box.Pos > len(rs) {
		return false
	}

	bestLen := 0
	for _, m := range markers {
		mr := []rune(m)
		if len(mr) <= box.Pos && len(mr) > bestLen {
			match := true
			start := box.Pos - len(mr)
			for idx, r := range mr {
				if rs[start+idx] != r {
					match = false
					break
				}
			}
			if match {
				bestLen = len(mr)
			}
		}
	}
	if bestLen == 0 {
		return false
	}

	box.pushUndo("delete")
	out := make([]rune, 0, len(rs)-bestLen)
	out = append(out, rs[:box.Pos-bestLen]...)
	out = append(out, rs[box.Pos:]...)
	box.Text = string(out)
	box.Pos -= bestLen
	box.GoalCol = -1
	box.histIdx = -1
	return true
}

// DeleteMarker löscht einen unmittelbar rechts vom Cursor stehenden Paste-/Bild-Marker atomar.
func (p *PasteExtension) DeleteMarker(box *Box) bool {
	if p == nil || box == nil {
		return false
	}
	if _, _, hasSel := box.Selection(); hasSel {
		return false
	}
	markers := p.knownMarkers()
	if len(markers) == 0 {
		return false
	}

	rs := []rune(box.Text)
	if box.Pos < 0 || box.Pos >= len(rs) {
		return false
	}

	bestLen := 0
	for _, m := range markers {
		mr := []rune(m)
		if box.Pos+len(mr) <= len(rs) && len(mr) > bestLen {
			match := true
			for idx, r := range mr {
				if rs[box.Pos+idx] != r {
					match = false
					break
				}
			}
			if match {
				bestLen = len(mr)
			}
		}
	}
	if bestLen == 0 {
		return false
	}

	box.pushUndo("delete")
	out := make([]rune, 0, len(rs)-bestLen)
	out = append(out, rs[:box.Pos]...)
	out = append(out, rs[box.Pos+bestLen:]...)
	box.Text = string(out)
	box.GoalCol = -1
	box.histIdx = -1
	return true
}

// HandleKey verarbeitet ctrl+v sowie atomares Backspace/Delete für Paste- und Bild-Marker.
func (p *PasteExtension) HandleKey(ctx context.Context, box *Box, key KeyEvent) bool {
	if p == nil || box == nil || !box.Session {
		return false
	}
	switch key.Name {
	case "ctrl+v":
		marker, _, err := p.SaveClipboardImage(ctx)
		if err != nil {
			box.setValidationNote(fmt.Sprintf("Zwischenablage-Bild fehlgeschlagen: %s", err.Error()))
			return true
		}
		if marker == "" {
			box.setValidationNote("Kein Bild in der Zwischenablage")
			return true
		}
		box.clearValidationNote()
		box.Paste(marker)
		return true
	case "backspace":
		return p.BackspaceMarker(box)
	case "delete":
		return p.DeleteMarker(box)
	}
	return false
}

// Expand ersetzt Text-Marker durch Volltext und Image-Marker durch [Image <path>],
// und hängt jedes referenzierte Bild genau einmal als image_url-Data-URL via Agent.Attach an.
func (p *PasteExtension) Expand(ctx context.Context, text string) (string, error) {
	if p == nil || text == "" {
		return text, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	p.mu.Lock()
	p.ensureMapsLocked()
	texts := make(map[string]string, len(p.texts))
	for k, v := range p.texts {
		texts[k] = v
	}
	images := make(map[string]string, len(p.images))
	for k, v := range p.images {
		images[k] = v
	}
	p.mu.Unlock()

	if len(texts) == 0 && len(images) == 0 {
		return text, nil
	}

	allMarkers := make([]string, 0, len(texts)+len(images))
	for m := range texts {
		allMarkers = append(allMarkers, m)
	}
	for m := range images {
		allMarkers = append(allMarkers, m)
	}

	var b strings.Builder
	var toAttach []string
	seenAttach := make(map[string]bool)

	pos := 0
	for pos < len(text) {
		bestIdx := -1
		bestMarker := ""
		for _, m := range allMarkers {
			idx := strings.Index(text[pos:], m)
			if idx < 0 {
				continue
			}
			absIdx := pos + idx
			if bestIdx < 0 || absIdx < bestIdx || (absIdx == bestIdx && len(m) > len(bestMarker)) {
				bestIdx = absIdx
				bestMarker = m
			}
		}
		if bestIdx < 0 {
			b.WriteString(text[pos:])
			break
		}
		b.WriteString(text[pos:bestIdx])
		if fullText, ok := texts[bestMarker]; ok {
			b.WriteString(fullText)
		} else if imgPath, ok := images[bestMarker]; ok {
			b.WriteString(fmt.Sprintf("[Image %s]", imgPath))
			if !seenAttach[imgPath] {
				seenAttach[imgPath] = true
				toAttach = append(toAttach, imgPath)
			}
		}
		pos = bestIdx + len(bestMarker)
	}

	for _, imgPath := range toAttach {
		p.mu.Lock()
		already := p.attachedImages[imgPath]
		p.mu.Unlock()
		if already {
			continue
		}

		raw, err := readFileNoFollowLimited(imgPath, maxClipboardImageBytes)
		if err != nil {
			return "", err
		}
		dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw)
		part := llm.ContentPart{
			Type:     "image_url",
			ImageURL: &llm.ImageURL{URL: dataURL},
		}
		if p.Agent != nil {
			if err := p.Agent.Attach(ctx, part); err != nil {
				return "", err
			}
		} else if p.Hooks != nil {
			if _, err := p.Hooks.InvokeContext(ctx, "agent.attach", nil, part); err != nil {
				return "", err
			}
		}

		p.mu.Lock()
		p.attachedImages[imgPath] = true
		p.mu.Unlock()
	}

	return b.String(), nil
}

func (p *PasteExtension) onInputPaste(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	text, ok := call.Args[0].(string)
	if !ok {
		return nil
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := p.HandlePaste(ctx, text)
	if err != nil {
		return err
	}
	call.SetResult(res)
	return nil
}

func (p *PasteExtension) onInputKey(call *core.Call) error {
	if call == nil || len(call.Args) < 2 {
		return nil
	}
	box, ok := call.Args[0].(*Box)
	if !ok || box == nil {
		return nil
	}
	key, ok := call.Args[1].(KeyEvent)
	if !ok {
		return nil
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if p.HandleKey(ctx, box, key) {
		call.SetResult(true)
	}
	return nil
}

func (p *PasteExtension) onAgentContent(call *core.Call) error {
	if call == nil {
		return nil
	}
	var text string
	if s, ok := call.Result.(string); ok {
		text = s
	} else if len(call.Args) > 0 {
		text, _ = call.Args[0].(string)
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	expanded, err := p.Expand(ctx, text)
	if err != nil {
		return err
	}
	call.Result = expanded
	return nil
}

func (p *PasteExtension) onChatReset(_ *core.Call) error {
	p.Reset()
	return nil
}

// RegisterHooks registriert die Hooks der PasteExtension.
func (p *PasteExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("input.paste", 0, p.onInputPaste)
	hooks.Before("input.key", 0, p.onInputKey)
	hooks.After("agent.content", 0, p.onAgentContent)
	hooks.After("chat.new", 0, p.onChatReset)
	hooks.After("chat.start", 0, p.onChatReset)
}

// Register registriert die Hooks der PasteExtension.
func (p *PasteExtension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	p.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte paste-Plugin für die PluginRegistry.
func (p *PasteExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "paste",
		Meta: core.PluginMeta{
			Description: "Langtext-Paste-Marker, Clipboard-Bilder und agent.content-Expansion",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before("input.paste", 0, p.onInputPaste)
			reg.Before("input.key", 0, p.onInputKey)
			reg.After("agent.content", 0, p.onAgentContent)
			reg.After("chat.new", 0, p.onChatReset)
			reg.After("chat.start", 0, p.onChatReset)
		},
	}
}
