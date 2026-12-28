// Package tui is the bubbletea-driven interactive launcher. It renders a
// navigable stack of menus described by internal/menu. Each entry on the
// stack comes from the root client picker, built from internal/clients, or
// from a sub-menu pushed by a client's action closure. The TUI owns only the
// preflight HTTP check, a single-line text input step and the error screens.
// Everything else is a Menu value.
package tui

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/tailscale/aperture-cli/internal/bridges"
	"github.com/tailscale/aperture-cli/internal/clients"
	"github.com/tailscale/aperture-cli/internal/config"
	"github.com/tailscale/aperture-cli/internal/connection"
	"github.com/tailscale/aperture-cli/internal/menu"
)

type step int

const (
	stepPreflight step = iota
	stepMenu           // rendering the top of the stack
	stepInput          // single-line text input (add-endpoint)
	stepError          // fatal/fixable error message
)

var (
	titleStyle    = lipgloss.NewStyle().Bold(true).MarginBottom(1)
	selectedStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
	errorStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Bold(true)
	dimStyle      = lipgloss.NewStyle().Faint(true)
	greenStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	// authStyle colors the login link at the foot of the connect screen. It
	// uses the palette's bright green on a dark terminal and plain green on a
	// light one, where bright green is unreadable.
	authStyle = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "2", Dark: "10"})

	dotYellow = lipgloss.NewStyle().Foreground(lipgloss.Color("3")).Render("●")
	dotGreen  = lipgloss.NewStyle().Foreground(lipgloss.Color("2")).Render("●")
	dotRed    = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Render("●")
)

// NewModel returns the TUI model. start is the endpoint to open on, which is
// the saved active one unless the invocation named another.
func NewModel(g *config.Global, buildVersion string, machines *bridges.Machines, start config.Endpoint) tea.Model {
	return &model{
		g:            g,
		buildVersion: buildVersion,
		machines:     machines,
		start:        start,
		step:         stepPreflight,
	}
}

type model struct {
	g            *config.Global
	buildVersion string
	machines     *bridges.Machines
	// start is not necessarily in settings yet: one named on the command line
	// is written on the way in and taken back out if the attempt is abandoned,
	// same as one typed into the connection picker.
	start config.Endpoint

	step step

	// Terminal dimensions, refreshed on tea.WindowSizeMsg. Zero until the
	// first message arrives.
	width, height int

	// Menu stack. The top (last element) is what's rendered and receives key
	// input during stepMenu.
	stack []*menu.Menu
	// Per-menu cursor positions, one per stack entry.
	cursors []int
	// Active filter state for the top menu when top.Filterable is true.
	filtering   bool
	filter      textField
	inputTitle  string
	inputPrompt string
	input       textField
	inputOnSave func(value string) tea.Cmd

	// Error screen state.
	errMsg string

	// Preflight state.
	act              *activation
	activationSeq    int
	preflightErr     string
	forcedToEndpoint bool // true when preflight failure dropped user on endpoints menu
	bridgeLogs       []bridgeLine
	failedEndpoint   config.Endpoint
	connected        bool
	// quitAfterRemoval is true when Ctrl+C was pressed while a removal was on
	// the tailnet. bridgeRemoved quits once the outcome has been applied.
	quitAfterRemoval bool
}

// activation holds the presentation state of the connection attempt on
// screen: its identity, its cancellation handle and the URL the user can type
// over the top of it. The log tail stays on the model because the failure
// screen outlives the attempt.
//
// cancel is nil for an attempt that cannot be interrupted, such as the
// post-launch re-check. A nil cancel makes Esc and the inline override inert.
type activation struct {
	id int
	// attempt is the ConnectionAttempt this screen shows. Nil for the wait a
	// bridge removal puts on the same screen.
	attempt *bridges.Attempt
	label   string
	started time.Time
	cancel  context.CancelFunc
	logCh   chan bridgeLine
	logCtx  context.Context
	// phase is the phase this attempt is in. phaseSet distinguishes "not
	// started" from StartingMachine, because StartingMachine is the zero value.
	phase    connection.Phase
	phaseSet bool
	// authURL is the Tailscale login link already shown for this attempt. The
	// control plane can re-send the link on the bus. Remembering it keeps the
	// browser from opening again on each repeat.
	authURL string
	// copied records that the login link reached the terminal's clipboard, so
	// the copy button can say so. A click that does nothing visible reads as a
	// button that does not work.
	copied bool
	// override is the inline "different Aperture URL" editor shown while a
	// bridge attempt runs.
	override textField
}

// logLine stamps a line the TUI itself produces (a browser or clipboard
// failure) against the same clock the bridge's own lines are stamped with.
func (a *activation) logLine(text string) bridgeLine {
	return bridgeLine{elapsed: time.Since(a.started), event: connection.Note(text)}
}

// entered records a phase the attempt moved into, and reports whether it moved.
// The attempt owns the rule rather than the bridge because phases arrive from
// both the IPN bus and the manager, and only something seeing both can order
// them. A bus that re-notifies NeedsLogin would otherwise walk the user back.
func (a *activation) entered(p connection.Phase) bool {
	if a.phaseSet && p <= a.phase {
		return false
	}
	a.phase, a.phaseSet = p, true
	return true
}

// endpoint returns the Endpoint the attempt on screen is trying, or nil when
// the screen shows something else.
func (a *activation) endpoint() config.Endpoint {
	if a == nil || a.attempt == nil {
		return nil
	}
	return a.attempt.Endpoint
}

// canCancel reports whether Esc can interrupt this attempt.
func (a *activation) canCancel() bool { return a != nil && a.cancel != nil }

// removing reports whether the screen is showing a bridge removal rather than
// a connection attempt.
func (a *activation) isRemoving() bool { return a != nil && a.attempt == nil && a.logCh != nil }

// canOverride reports whether the attempt accepts a typed URL in place of the
// one being probed. Only bridge attempts start from a guessed URL.
func (a *activation) canOverride() bool {
	_, bridged := a.endpoint().(config.BridgeEndpoint)
	return a.canCancel() && bridged
}

// textField is the shared single-line editor behind the add-endpoint input
// step and the inline URL override on the connect screen.
type textField struct {
	value string
	err   string
}

// insert appends the text a key press carries. A pasted URL arrives as many
// runes in one message, and dropping it leaves the user retyping an endpoint by
// hand. Named keys and Alt chords carry no text: matching on the key's String()
// would append "up" when someone presses Up.
func (f *textField) insert(msg tea.KeyMsg) {
	if msg.Alt || (msg.Type != tea.KeyRunes && msg.Type != tea.KeySpace) {
		return
	}
	if len(msg.Runes) == 0 {
		return
	}
	for _, r := range msg.Runes {
		if unicode.IsControl(r) {
			return
		}
	}
	f.value += string(msg.Runes)
	f.err = ""
}

func (f *textField) backspace() {
	if f.value == "" {
		return
	}
	_, size := utf8.DecodeLastRuneInString(f.value)
	f.value = f.value[:len(f.value)-size]
	f.err = ""
}

func (f *textField) reset() { *f = textField{} }

// Init opens on m.start through connectVia. An endpoint from the command line
// may not be in settings yet, and connectVia writes it there so the failure
// screen can name it. For the saved endpoint the two calls are the same.
func (m *model) Init() tea.Cmd {
	start := m.start
	if start == nil {
		start = m.g.ActiveEndpoint()
	}
	return m.connectVia(start, false)
}

// endpointActivationResult carries an attempt's outcome to the update loop,
// where settings may be written.
type endpointActivationResult struct {
	// id identifies the attempt this result belongs to. A result whose id no
	// longer matches the current attempt is stale: the user cancelled it or
	// typed a different URL over it, and its outcome must not be applied.
	id      int
	gateway bridges.Gateway
	err     error
}

// bridgeLine pairs one event the attempt reported with how far into the
// attempt it arrived. The elapsed time is the reason this is not a string. A
// bridge that takes half a minute spends it in the control plane, the browser
// or the first dial, and an unstamped log cannot say which. Three fixes were
// aimed without knowing.
type bridgeLine struct {
	elapsed time.Duration
	event   connection.Event
}

// String renders a log line the way the connect screen shows it. The event's
// text is flattened to one line because the screen wraps and indents each
// line itself. An embedded newline would land unindented and miscount the
// rows to repaint, and control plane errors carry their request ID on a
// second line.
func (l bridgeLine) String() string {
	return fmt.Sprintf("+%-6s %s", l.elapsed.Round(100*time.Millisecond), strings.Join(strings.Fields(describe(l.event)), " "))
}

// describe returns the text the user reads for an event.
func describe(e connection.Event) string {
	switch {
	case e.Phase != 0:
		return phaseLabel(e.Phase)
	case e.Link != nil:
		return "Authorize this bridge at " + e.Link.String()
	}
	return e.Note
}

// phaseLabel names the wait from the user's side. The attempt's elapsed clock
// supplies the "how long".
func phaseLabel(p connection.Phase) string {
	switch p {
	case connection.StartingMachine:
		return "Starting the bridge"
	case connection.AwaitingLoginLink:
		return "Waiting for a login link"
	case connection.AwaitingAuthorization:
		return "Waiting for you to authorize this bridge"
	case connection.JoiningTailnet:
		return "Joining the tailnet"
	case connection.FindingEndpoint:
		return "Looking for the Aperture on the tailnet"
	case connection.AskingForModels:
		return "Asking the Aperture for its models"
	}
	return p.String()
}

type bridgeLogMsg struct {
	ch   chan bridgeLine
	line bridgeLine
}
type bridgeLogDoneMsg struct{ ch chan bridgeLine }

// browserOpenMsg reports whether the desktop opener for a bridge login link
// started. id ties it to the attempt that asked, so a cancelled attempt's
// failure does not print over the next one.
type browserOpenMsg struct {
	id  int
	err error
}

func openURLCmd(id int, url string) tea.Cmd {
	return func() tea.Msg { return browserOpenMsg{id: id, err: openURL(url)} }
}

// clipboardMsg reports the outcome of a click on the login link's copy button.
type clipboardMsg struct {
	id  int
	err error
}

func copyURLCmd(id int, url string) tea.Cmd {
	return func() tea.Msg { return clipboardMsg{id: id, err: copyToClipboard(url)} }
}

// activationTickMsg repaints the connect screen once a second so a slow attempt
// is visibly still running. Bring-up and the model fetch can take tens of
// seconds logging nothing, and a frozen screen looks like a hang.
type activationTickMsg struct{ id int }

func activationTick(id int) tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return activationTickMsg{id: id} })
}

type quitMsg struct{ Err error }

// activateEndpointCmd connects to ep. When ep is the attempt already on
// screen, this is a retry and keeps what that attempt knows: the original of
// a pending edit and whether it wrote ep into settings.
func (m *model) activateEndpointCmd(ep config.Endpoint) tea.Cmd {
	if m.act != nil && m.act.attempt != nil && m.act.endpoint() == ep {
		return m.startAttempt(m.act.attempt.Retry())
	}
	return m.connect(ep, false, nil)
}

// connect begins an attempt at ep and puts it on screen. switchTailnet logs
// the bridge out first, so the attempt starts from a login prompt rather than
// the tailnet it is on. replacing is the original of a URL edit.
func (m *model) connect(ep config.Endpoint, switchTailnet bool, replacing config.Endpoint) tea.Cmd {
	a, err := bridges.BeginAttempt(m.g, ep, switchTailnet, replacing)
	if err != nil {
		return simpleErrorCmd(err)
	}
	return m.startAttempt(a)
}

// start puts a prepared attempt on the connect screen and runs it. The
// attempt's outcome comes back as an endpointActivationResult and is applied
// there, on this loop, where settings are read.
func (m *model) startAttempt(a *bridges.Attempt) tea.Cmd {
	m.stopActivation()
	m.step = stepPreflight
	m.preflightErr = ""
	m.bridgeLogs = nil
	if a.InvalidatesActive {
		m.connected = false
	}

	ctx, cancel := context.WithCancel(context.Background())
	m.activationSeq++
	act := &activation{
		id:      m.activationSeq,
		attempt: a,
		label:   "Checking " + a.Endpoint.URL() + " ...",
		started: time.Now(),
		cancel:  cancel,
	}
	m.act = act
	machines := m.machines

	if _, bridged := a.Endpoint.(config.BridgeEndpoint); !bridged {
		run := func() tea.Msg {
			defer cancel()
			gw, err := a.Run(ctx, machines, nil)
			return endpointActivationResult{id: act.id, gateway: gw, err: err}
		}
		return tea.Batch(run, activationTick(act.id))
	}

	ch := make(chan bridgeLine, 32)
	act.logCh = ch
	act.logCtx = ctx
	act.label = "Connecting bridge " + a.Bridge().Name + " to " + a.Endpoint.URL() + " ..."
	if a.SwitchesTailnet() {
		act.label = "Switching bridge " + a.Bridge().Name + " to a different tailnet ..."
	}
	emit := bridgeLogSink(ctx, ch, act.started)
	run := func() tea.Msg {
		defer cancel()
		gw, err := a.Run(ctx, machines, emit)
		return endpointActivationResult{id: act.id, gateway: gw, err: err}
	}
	return tea.Batch(run, waitBridgeLog(ctx, ch), activationTick(act.id))
}

// stopActivation ends the in-flight attempt without touching settings. The
// attempt's own goroutine still delivers a result; the id check in Update
// discards it.
func (m *model) stopActivation() {
	act := m.act
	if act == nil {
		return
	}
	if act.cancel != nil {
		act.cancel()
		act.cancel = nil
	}
	act.logCh = nil
	act.logCtx = nil
}

// discardActivation stops the in-flight attempt and removes the endpoint this
// flow added for it, so an abandoned connection leaves nothing behind.
func (m *model) discardActivation() error {
	act := m.act
	if act == nil {
		return nil
	}
	m.stopActivation()
	return act.attempt.Abandon(m.g)
}

// cancelActivation abandons the attempt on screen and returns to the menu the
// user started it from. At startup there is no such menu, so the setup guide
// takes its place.
func (m *model) cancelActivation() (tea.Model, tea.Cmd) {
	act := m.act
	if act == nil {
		return m, nil
	}
	endpoint := act.endpoint()
	if err := m.discardActivation(); err != nil {
		slog.Error("discarding activation failed", "err", err)
		m.errMsg = "could not remove endpoint: " + err.Error()
		m.step = stepError
		return m, nil
	}
	m.act = nil
	m.step = stepMenu
	_, activeBridged := m.g.ActiveEndpoint().(config.BridgeEndpoint)
	if len(m.stack) == 0 || !m.connected && activeBridged {
		m.preflightErr = "connection cancelled"
		m.forcedToEndpoint = true
		m.failedEndpoint = endpoint
		m.resetStack(m.setupGuideMenu())
	}
	return m, tea.ClearScreen
}

// overrideActivationURL swaps the URL being probed for one the user typed,
// without waiting for the guess to time out.
func (m *model) overrideActivationURL(value string) (tea.Model, tea.Cmd) {
	act := m.act
	if act == nil {
		return m, nil
	}
	url, err := config.ParseEndpointURL(value)
	if err != nil {
		// Keep the running attempt: the typo costs nothing, and the guess
		// may still land while the user fixes it.
		act.override.err = err.Error()
		return m, nil
	}
	next := act.endpoint().WithURL(url)
	if next == act.endpoint() {
		act.override.reset()
		return m, nil
	}
	return m, m.retargetActivation(next)
}

// retargetActivation replaces an attempt's candidate while retaining the
// original endpoint of a pending edit. Both URL editors use this path.
func (m *model) retargetActivation(next config.Endpoint) tea.Cmd {
	act := m.act
	if act == nil || act.attempt == nil {
		return m.connect(next, false, nil)
	}
	m.stopActivation()
	a, err := act.attempt.Retarget(m.g, next)
	if err != nil {
		slog.Error("retargeting activation failed", "err", err)
		m.errMsg = err.Error()
		m.step = stepError
		return nil
	}
	return m.startAttempt(a)
}

// bridgeLogSink returns the function the attempt reports events to on their
// way to the update loop. Only diagnostics are dropped when the buffer is
// full. Everything else waits for room, bounded by the attempt's
// cancellation. This sink used to drop whatever arrived, and under -debug
// tsnet's backend logger shares it, so a burst of chatter could take the
// login link with it.
func bridgeLogSink(ctx context.Context, ch chan<- bridgeLine, started time.Time) func(connection.Event) {
	return func(ev connection.Event) {
		if ev.Droppable() {
			ev.Note = strings.TrimSpace(ev.Note)
			if ev.Note == "" {
				return
			}
		}
		// Stamped here rather than where the message is handled: a burst of
		// tsnet logs queues in the channel, and a stamp read after the queue
		// would attribute the queueing delay to the wrong line.
		line := bridgeLine{elapsed: time.Since(started), event: ev}
		select {
		case <-ctx.Done():
			return
		default:
		}
		if ev.Droppable() {
			// No ctx case: it was just checked, and a select that offers both
			// picks between them at random when the send would also succeed.
			select {
			case ch <- line:
			default:
			}
			return
		}
		select {
		case <-ctx.Done():
		case ch <- line:
		}
	}
}

func waitBridgeLog(ctx context.Context, ch chan bridgeLine) tea.Cmd {
	return func() tea.Msg {
		// Drain anything already logged before observing cancellation. This
		// preserves the final dial/proxy error when preflight cancels the log
		// context immediately after the request returns.
		select {
		case line := <-ch:
			return bridgeLogMsg{ch: ch, line: line}
		default:
		}
		select {
		case line := <-ch:
			return bridgeLogMsg{ch: ch, line: line}
		case <-ctx.Done():
			return bridgeLogDoneMsg{ch: ch}
		}
	}
}

func (m *model) quitCmd() tea.Cmd {
	// The removal's outcome decides whether the records naming the device
	// are dropped. Closing the Machines now would cancel the logout, and
	// quitting before the outcome arrives would leave settings naming a
	// device that may be gone. bridgeRemoved quits once the outcome has
	// been applied.
	if m.act.isRemoving() {
		m.quitAfterRemoval = true
		return nil
	}
	var cancel context.CancelFunc
	if m.act != nil {
		cancel = m.act.cancel
	}
	machines := m.machines
	return func() tea.Msg {
		if cancel != nil {
			cancel()
		}
		return quitMsg{Err: machines.Close()}
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case endpointActivationResult:
		if m.act == nil || msg.id != m.act.id {
			// Cancelled or overridden: a newer attempt owns the screen.
			return m, nil
		}
		m.act.cancel = nil
		a := m.act.attempt
		if msg.err != nil {
			slog.Error("endpoint activation failed", "err", msg.err)
			if a.TargetsActive {
				m.connected = false
			}
			m.preflightErr = msg.err.Error()
			m.forcedToEndpoint = true
			m.failedEndpoint = a.Endpoint
			m.step = stepMenu
			m.resetStack(m.setupGuideMenu())
			return m, nil
		}
		if err := a.Commit(m.g, msg.gateway); err != nil {
			slog.Error("endpoint commit failed", "err", err)
			m.preflightErr = err.Error()
			m.forcedToEndpoint = true
			m.failedEndpoint = a.Endpoint
			m.step = stepMenu
			m.resetStack(m.setupGuideMenu())
			return m, nil
		}
		m.connected = true
		m.preflightErr = ""
		m.forcedToEndpoint = false
		m.failedEndpoint = nil
		m.step = stepMenu
		m.resetStack(m.rootMenu())
		return m, tea.ClearScreen

	case bridgeRemovedMsg:
		return m.bridgeRemoved(msg)

	case bridgeLogMsg:
		if m.act == nil || m.act.logCh != msg.ch {
			return m, nil
		}
		next := waitBridgeLog(m.act.logCtx, m.act.logCh)
		switch {
		case msg.line.event.Link != nil:
			url := msg.line.event.Link.String()
			if url == m.act.authURL {
				return m, next // the control plane re-sent the same link
			}
			// Not appended to the log tail: the footer owns the link now, and
			// two copies of a 60 character URL on one screen is noise.
			m.act.authURL = url
			m.act.copied = false
			return m, tea.Batch(next, openURLCmd(m.act.id, url))
		case msg.line.event.Phase != 0:
			if !m.act.entered(msg.line.event.Phase) {
				return m, next
			}
		}
		m.bridgeLogs = appendBridgeLog(m.bridgeLogs, msg.line)
		return m, next

	case activationTickMsg:
		if m.step != stepPreflight || m.act == nil || m.act.id != msg.id {
			return m, nil
		}
		return m, activationTick(msg.id)

	case browserOpenMsg:
		// Only the failure is worth a line: a browser that opened is on the
		// user's screen and the link is already in the footer. Over SSH the
		// failure is the common case, not an edge case.
		if m.act == nil || m.act.id != msg.id || msg.err == nil {
			return m, nil
		}
		m.bridgeLogs = appendBridgeLog(m.bridgeLogs, m.act.logLine("Could not open a browser here ("+msg.err.Error()+"). Use the link below to authorize."))
		return m, nil

	case clipboardMsg:
		if m.act == nil || m.act.id != msg.id {
			return m, nil
		}
		if msg.err != nil {
			m.bridgeLogs = appendBridgeLog(m.bridgeLogs, m.act.logLine("Could not copy the link ("+msg.err.Error()+"). Select it above instead."))
			return m, nil
		}
		m.act.copied = true
		return m, nil

	case bridgeLogDoneMsg:
		if m.act != nil && m.act.logCh == msg.ch {
			m.act.logCh = nil
			m.act.logCtx = nil
		}
		return m, nil

	case quitMsg:
		// A shutdown error is not shown here. Machines.Close memoizes it, so
		// a second Close from an error screen would return the same error
		// and the user could never leave. main calls Close again after the
		// terminal is back and reports the error on stderr.
		if msg.Err != nil {
			slog.Error("shutting down bridges", "err", msg.Err)
		}
		return m, tea.Quit

	case menu.ExecDoneMsg:
		if msg.Err != nil {
			slog.Error("client process exited with error", "err", msg.Err)
		}
		// A client's foreground launch has exited. Re-run preflight: the
		// user may have changed things outside the launcher while the
		// agent was running.
		m.popToRoot()
		cmd := m.connect(m.g.ActiveEndpoint(), false, nil)
		// No cancel handle: this re-check owns the screen until it answers.
		if m.act != nil {
			m.act.cancel = nil
		}
		return m, cmd

	case menu.InstallDoneMsg:
		if msg.Err != nil {
			slog.Error("client install failed", "err", msg.Err)
			m.errMsg = "Install failed: " + msg.Err.Error()
			m.step = stepError
			return m, nil
		}
		// Rebuild the root menu so install state is reflected.
		m.step = stepMenu
		m.resetStack(m.rootMenu())
		return m, tea.ClearScreen

	case menu.LaunchDoneMsg:
		if msg.Err != nil {
			slog.Error("desktop launch failed", "err", msg.Err)
			m.errMsg = "Launch failed: " + msg.Err.Error()
			m.step = stepError
			return m, nil
		}
		// Desktop-style launch returned immediately; stay on root menu.
		m.popToRoot()
		m.step = stepMenu
		m.resetStack(m.rootMenu())
		return m, tea.ClearScreen

	case menu.SimpleDoneMsg:
		if msg.Err != nil {
			slog.Error("menu action failed", "err", msg.Err)
			m.errMsg = msg.Err.Error()
			m.step = stepError
			return m, nil
		}
		m.popOne()
		return m, nil

	case tea.KeyMsg:
		switch m.step {
		case stepPreflight:
			return m.updatePreflight(msg)
		case stepError:
			switch msg.String() {
			case "ctrl+c", "q":
				return m, m.quitCmd()
			default:
				m.step = stepMenu
				return m, nil
			}
		case stepInput:
			return m.updateInput(msg)
		case stepMenu:
			return m.updateMenu(msg)
		}
	}
	return m, nil
}

const bridgeLogLimit = 12

// appendBridgeLog bounds the on-screen bridge log while retaining the
// diagnostics produced by aperture-cli itself. Verbose tsnet messages can be
// frequent enough to otherwise evict the network identity, target visibility,
// and dial failure that -debug is intended to expose.
func appendBridgeLog(logs []bridgeLine, line bridgeLine) []bridgeLine {
	logs = append(logs, line)
	for len(logs) > bridgeLogLimit {
		drop := 0
		for i, line := range logs {
			if !line.isImportant() {
				drop = i
				break
			}
		}
		logs = append(logs[:drop], logs[drop+1:]...)
	}
	return logs
}

// important reports whether this line survives trimming. A phase always does:
// the phases are the record of where the time went, and evicting one to make
// room for tsnet chatter puts a gap in exactly the thing the log is for.
func (l bridgeLine) isImportant() bool {
	return !l.event.Droppable() || importantBridgeLog(l.event.Note)
}

func importantBridgeLog(line string) bool {
	for _, prefix := range []string{
		"Could not open a browser here",
		"Could not copy the link",
		"Bridge network:",
		"Bridge health:",
		"Bridge target ",
		"Bridge dial failed:",
		"Bridge proxy error:",
		"Could not read bridge network status:",
	} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func (m *model) updateMenu(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	top := m.top()
	if top == nil {
		return m, nil
	}
	cursor := m.cursor()

	if m.filtering && top.Filterable {
		return m.updateMenuFilter(msg, top, cursor)
	}

	switch msg.String() {
	case "ctrl+c":
		return m, m.quitCmd()

	case "q":
		// "q" quits from the root only; on sub-menus it pops.
		if len(m.stack) <= 1 {
			return m, m.quitCmd()
		}
		m.popOne()
		return m, tea.ClearScreen

	case "esc":
		if top.Filterable && m.filter.value != "" {
			m.clearFilter()
			m.snapCursorVisible(top)
			return m, nil
		}
		if top.OnBack != nil {
			if cmd := top.OnBack(); cmd != nil {
				return m, cmd
			}
			return m, nil
		}
		if len(m.stack) <= 1 {
			// Root menu ignores Esc.
			return m, nil
		}
		m.popOne()
		return m, tea.ClearScreen

	case "/":
		if top.Filterable {
			m.filtering = true
			return m, nil
		}

	case "up", "k":
		visible, _, _ := m.menuLayout(top)
		if p := visiblePos(visible, cursor); p > 0 {
			m.setCursor(visible[p-1])
		}
		return m, nil

	case "down", "j":
		visible, _, _ := m.menuLayout(top)
		if p := visiblePos(visible, cursor); p >= 0 && p < len(visible)-1 {
			m.setCursor(visible[p+1])
		}
		return m, nil

	case "pgup":
		visible, _, _ := m.menuLayout(top)
		if p := visiblePos(visible, cursor); p > 0 {
			step := max(m.viewportRows(top)-2, 1)
			m.setCursor(visible[max(p-step, 0)])
		}
		return m, nil

	case "pgdown":
		visible, _, _ := m.menuLayout(top)
		if p := visiblePos(visible, cursor); p >= 0 && p < len(visible)-1 {
			step := max(m.viewportRows(top)-2, 1)
			m.setCursor(visible[min(p+step, len(visible)-1)])
		}
		return m, nil

	case "left", "h":
		visible, twoCols, half := m.menuLayout(top)
		if !twoCols {
			return m, nil
		}
		if p := visiblePos(visible, cursor); p >= half {
			m.setCursor(visible[p-half])
		}
		return m, nil

	case "right", "l":
		visible, twoCols, half := m.menuLayout(top)
		if !twoCols {
			return m, nil
		}
		if p := visiblePos(visible, cursor); p >= 0 && p < half && p+half < len(visible) {
			m.setCursor(visible[p+half])
		}
		return m, nil

	case "enter":
		return m.activate(cursor)
	}

	s := msg.String()
	// Explicit Shortcut wins over auto-assigned tokens (supports named keys
	// like "tab" as well as single characters like "d" or "s").
	// Hidden items are allowed: the root menu registers Settings and
	// Install-agents as hidden Shortcut-only rows.
	for i, it := range top.Items {
		if it.Disabled {
			continue
		}
		if it.Shortcut != "" && it.Shortcut == s {
			return m.activate(i)
		}
	}
	if len(s) != 1 {
		return m, nil
	}
	// Auto-assigned or explicit-Digit token.
	visible, _, _ := m.menuLayout(top)
	tokens := assignTokens(top.Items)
	for _, i := range visible {
		if tokens[i] != "" && tokens[i] == s {
			return m.activate(i)
		}
	}
	return m, nil
}

func (m *model) updateMenuFilter(msg tea.KeyMsg, top *menu.Menu, cursor int) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, m.quitCmd()
	case "esc":
		m.clearFilter()
		m.snapCursorVisible(top)
		return m, nil
	case "enter":
		visible, _, _ := m.menuLayout(top)
		if len(visible) == 0 {
			return m, nil
		}
		if visiblePos(visible, cursor) < 0 {
			cursor = visible[0]
		}
		m.filtering = false
		return m.activate(cursor)
	case "up":
		visible, _, _ := m.menuLayout(top)
		if p := visiblePos(visible, cursor); p > 0 {
			m.setCursor(visible[p-1])
		}
		return m, nil
	case "down":
		visible, _, _ := m.menuLayout(top)
		if p := visiblePos(visible, cursor); p >= 0 && p < len(visible)-1 {
			m.setCursor(visible[p+1])
		}
		return m, nil
	case "pgup":
		visible, _, _ := m.menuLayout(top)
		if p := visiblePos(visible, cursor); p > 0 {
			step := max(m.viewportRows(top)-2, 1)
			m.setCursor(visible[max(p-step, 0)])
		}
		return m, nil
	case "pgdown":
		visible, _, _ := m.menuLayout(top)
		if p := visiblePos(visible, cursor); p >= 0 && p < len(visible)-1 {
			step := max(m.viewportRows(top)-2, 1)
			m.setCursor(visible[min(p+step, len(visible)-1)])
		}
		return m, nil
	case "tab":
		for i, it := range top.Items {
			if !it.Disabled && it.Shortcut == "tab" {
				return m.activate(i)
			}
		}
		return m, nil
	case "backspace":
		m.filter.backspace()
		m.snapCursorVisible(top)
		return m, nil
	default:
		m.filter.insert(msg)
		m.snapCursorVisible(top)
		return m, nil
	}
}

func (m *model) clearFilter() {
	m.filtering = false
	m.filter.reset()
}

func (m *model) snapCursorVisible(top *menu.Menu) {
	visible, _, _ := m.menuLayout(top)
	if len(visible) == 0 {
		return
	}
	if visiblePos(visible, m.cursor()) < 0 {
		m.setCursor(visible[0])
	}
}

func (m *model) activate(idx int) (tea.Model, tea.Cmd) {
	top := m.top()
	if top == nil || idx < 0 || idx >= len(top.Items) {
		return m, nil
	}
	item := top.Items[idx]
	if item.Disabled || item.Action == nil {
		return m, nil
	}
	// Only move the cursor onto visible rows. Hidden shortcut handlers, such
	// as the endpoints menu's "d" delete, read m.cursor() to know which
	// visible row to act on. Moving the cursor onto the hidden handler itself
	// would strand it off-screen and break subsequent actions.
	if !item.Hidden {
		m.setCursor(idx)
	}
	res := item.Action()
	return m.applyResult(res)
}

func (m *model) applyResult(res menu.Result) (tea.Model, tea.Cmd) {
	switch {
	case res.Quit:
		return m, m.quitCmd()
	case res.Pop:
		m.popOne()
		return m, tea.ClearScreen
	case res.Replace != nil:
		m.clearFilter()
		if len(m.stack) > 0 {
			m.stack[len(m.stack)-1] = res.Replace
			m.cursors[len(m.cursors)-1] = 0
		} else {
			m.stack = append(m.stack, res.Replace)
			m.cursors = append(m.cursors, 0)
		}
		return m, tea.ClearScreen
	case res.Next != nil:
		m.clearFilter()
		m.stack = append(m.stack, res.Next)
		m.cursors = append(m.cursors, 0)
		return m, tea.ClearScreen
	case res.Cmd != nil:
		return m, res.Cmd
	}
	return m, nil
}

func (m *model) updateInput(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, m.quitCmd()
	case "esc":
		m.step = stepMenu
		m.input.reset()
		return m, nil
	case "enter":
		v := strings.TrimSpace(m.input.value)
		if v == "" {
			return m, nil
		}
		fn := m.inputOnSave
		m.step = stepMenu
		m.input.reset()
		if fn != nil {
			return m, fn(v)
		}
		return m, nil
	case "backspace":
		m.input.backspace()
		return m, nil
	default:
		m.input.insert(msg)
		return m, nil
	}
}

// updatePreflight handles keys while a connection attempt is on screen. A
// bridge attempt starts from a guessed URL, so the user can type the real one
// over it instead of waiting for the guess to fail.
func (m *model) updatePreflight(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "ctrl+c" {
		return m, m.quitCmd()
	}
	// Before the override editor gets a look: that editor owns every printable
	// key while a bridge attempt runs, which is the same screen the login link
	// appears on, so the copy key has to be a chord the editor drops.
	if msg.String() == "ctrl+y" && m.act != nil && m.act.authURL != "" {
		return m, copyURLCmd(m.act.id, m.act.authURL)
	}
	if !m.act.canCancel() {
		return m, nil
	}
	if msg.String() == "esc" {
		return m.cancelActivation()
	}
	if !m.act.canOverride() {
		return m, nil
	}
	switch msg.String() {
	case "enter":
		v := strings.TrimSpace(m.act.override.value)
		if v == "" {
			return m, nil
		}
		return m.overrideActivationURL(v)
	case "backspace":
		m.act.override.backspace()
		return m, nil
	default:
		m.act.override.insert(msg)
		return m, nil
	}
}

// authCopyHint and authCopiedHint appear under the login link, before and
// after ctrl+y. The key has to be named on screen, because nothing about a
// URL suggests which chord copies it.
const (
	authCopyHint   = "ctrl+y to copy the link"
	authCopiedHint = "✓ copied to the clipboard"
	authProse      = "Authorize this bridge in your browser:"
)

// authFooter renders the login link pinned to the foot of the connect screen.
//
// The link owns its lines outright. Bubble Tea truncates any line wider than
// the terminal, so a long URL has to wrap. Prose sharing those lines would
// land in the selection when the user drags across them, and a browser strips
// a newline out of a URL but not an indent or a label. Every line carries the
// same OSC 8 hyperlink, tagged with one id so terminals rejoin the halves and
// ctrl-click survives.
func (m *model) authFooter() string {
	act := m.act
	if act == nil || act.authURL == "" {
		return ""
	}
	hint := authCopyHint
	if act.copied {
		hint = authCopiedHint
	}
	var sb strings.Builder
	// Styled a line at a time. lipgloss pads a multi-line block out to its
	// widest line, which would leave trailing spaces on a wrapped link.
	for _, line := range strings.Split(m.wrapText("", authProse), "\n") {
		sb.WriteString(authStyle.Render(line))
		sb.WriteString("\n")
	}
	for _, line := range strings.Split(m.wrapText("", act.authURL), "\n") {
		sb.WriteString(ansi.SetHyperlink(act.authURL, "id=aperture-auth"))
		sb.WriteString(authStyle.Render(line))
		sb.WriteString(ansi.ResetHyperlink())
		sb.WriteString("\n")
	}
	for i, line := range strings.Split(m.wrapText("", hint), "\n") {
		if i > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(dimStyle.Render(line))
	}
	return sb.String()
}

// activationElapsed counts the attempt up on screen. It starts at 2s so a
// connection that answers immediately does not flash a counter.
func activationElapsed(act *activation) string {
	if act == nil || act.started.IsZero() {
		return ""
	}
	if secs := int(time.Since(act.started).Seconds()); secs >= 2 {
		return fmt.Sprintf(" (%ds)", secs)
	}
	return ""
}

func (m *model) viewPreflight() string {
	label := "Checking " + m.g.ApertureHost + " ..."
	if m.act != nil && m.act.label != "" {
		label = m.act.label
	}
	var sb strings.Builder
	sb.WriteString(m.wrapText("", dotYellow+" "+label+activationElapsed(m.act)) + "\n")
	for _, line := range m.bridgeLogs {
		sb.WriteString(dimStyle.Render(m.wrapText("  ", line.String())))
		sb.WriteString("\n")
	}
	switch {
	case m.act.canOverride():
		sb.WriteString("\n")
		sb.WriteString(dimStyle.Render(m.wrapText("  ", "Different Aperture URL? Type it to connect there instead.")))
		sb.WriteString("\n")
		sb.WriteString("  > " + m.act.override.value + "█\n")
		if m.act.override.err != "" {
			sb.WriteString(errorStyle.Render(m.wrapText("  ", m.act.override.err)))
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
		sb.WriteString(dimStyle.Render("Enter to switch · Esc to cancel\n"))
	case m.act.canCancel():
		sb.WriteString("\n")
		sb.WriteString(dimStyle.Render("Esc to cancel\n"))
	}
	if footer := m.authFooter(); footer != "" {
		sb.WriteString("\n")
		sb.WriteString(footer)
		sb.WriteString("\n")
	}
	return sb.String()
}

func (m *model) View() string {
	switch m.step {
	case stepPreflight:
		return m.viewPreflight()
	case stepError:
		var sb strings.Builder
		sb.WriteString(errorStyle.Render("Error"))
		sb.WriteString("\n\n")
		sb.WriteString(m.wrapText("", m.errMsg))
		sb.WriteString("\n\n")
		sb.WriteString(dimStyle.Render("Any key to go back · q to quit\n"))
		return sb.String()
	case stepInput:
		var sb strings.Builder
		sb.WriteString(titleStyle.Render(m.inputTitle))
		sb.WriteString("\n")
		if m.inputPrompt != "" {
			sb.WriteString("  " + m.inputPrompt + "\n")
		}
		sb.WriteString("  > " + m.input.value + "█\n")
		sb.WriteString("\n")
		sb.WriteString(dimStyle.Render("Enter to save · Esc to cancel\n"))
		return sb.String()
	case stepMenu:
		return m.viewMenu()
	}
	return ""
}

func (m *model) viewMenu() string {
	top := m.top()
	if top == nil {
		return ""
	}
	var sb strings.Builder
	if header := m.menuHeader(top); header != "" {
		sb.WriteString(header)
	}
	if top.Title != "" {
		sb.WriteString(titleStyle.Render(top.Title))
		sb.WriteString("\n")
	}
	if top.Preamble != "" {
		for _, line := range strings.Split(top.Preamble, "\n") {
			sb.WriteString(dimStyle.Render(m.wrapText("  ", line)))
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}
	cursor := m.cursor()
	tokens := assignTokens(top.Items)
	visible, twoCols, half := m.menuLayout(top)

	if top.Filterable && (m.filtering || m.filter.value != "") {
		count := fmt.Sprintf("(%d matches)", len(visible))
		if len(visible) == 1 {
			count = "(1 match)"
		}
		if m.filtering {
			sb.WriteString("  " + selectedStyle.Render("Filter: ") + m.filter.value + "█  " + dimStyle.Render(count) + "\n\n")
		} else {
			sb.WriteString("  " + dimStyle.Render("Filter: "+m.filter.value+"  "+count+"  (/ to edit, esc to clear)") + "\n\n")
		}
	}

	if len(visible) == 0 && top.Filterable && m.filter.value != "" {
		sb.WriteString(dimStyle.Render("  No models match " + fmt.Sprintf("%q", m.filter.value) + "."))
		sb.WriteString("\n")
	}

	// Compute aligned label padding for Filterable single-column menus so
	// metadata descriptions line up neatly.
	labelPad := 0
	if top.Filterable && !twoCols {
		for _, i := range visible {
			if l := len(top.Items[i].Label); l > labelPad && top.Items[i].Description != "" {
				labelPad = l
			}
		}
		if labelPad > 44 {
			labelPad = 44
		}
	}

	// Viewport slicing for tall single-column Filterable menus.
	start, end := 0, len(visible)
	if top.Filterable && !twoCols {
		maxRows := m.viewportRows(top)
		if maxRows > 0 && len(visible) > maxRows {
			pos := visiblePos(visible, cursor)
			if pos < 0 {
				pos = 0
			}
			start = pos - maxRows/2
			if start < 0 {
				start = 0
			}
			if start+maxRows > len(visible) {
				start = len(visible) - maxRows
			}
			end = start + maxRows
		}
	}

	renderSlice := visible[start:end]
	plains := make(map[int]string, len(renderSlice))
	styleds := make(map[int]string, len(renderSlice))
	maxW := 0
	for _, i := range renderSlice {
		it := top.Items[i]
		tok := tokens[i]
		if tok == "" {
			tok = " "
		}
		gap := "  "
		if labelPad > 0 && it.Description != "" && len(it.Label) < labelPad {
			gap = strings.Repeat(" ", labelPad-len(it.Label)+2)
		}
		plain := fmt.Sprintf("  [%s] %s", tok, it.Label)
		if it.Description != "" {
			plain += gap + it.Description
		}
		styled := fmt.Sprintf("  [%s] %s", tok, it.Label)
		if it.Description != "" {
			styled += gap + dimStyle.Render(it.Description)
		}
		if it.Disabled {
			styled = dimStyle.Render(styled)
		} else if i == cursor {
			styled = selectedStyle.Render(styled)
		}
		plains[i] = plain
		styleds[i] = styled
		if w := len(plain); w > maxW {
			maxW = w
		}
	}

	if twoCols {
		colWidth := maxW + 4
		for r := range half {
			li := visible[r]
			sb.WriteString(styleds[li])
			sb.WriteString(strings.Repeat(" ", colWidth-len(plains[li])))
			if r+half < len(visible) {
				ri := visible[r+half]
				sb.WriteString(styleds[ri])
			}
			sb.WriteString("\n")
		}
	} else {
		if start > 0 {
			sb.WriteString(dimStyle.Render(fmt.Sprintf("  ↑ %d more", start)))
			sb.WriteString("\n")
		}
		for _, i := range renderSlice {
			sb.WriteString(styleds[i])
			sb.WriteString("\n")
			if top.Items[i].Digit == menu.DigitZero {
				sb.WriteString("\n")
			}
		}
		if end < len(visible) {
			sb.WriteString(dimStyle.Render(fmt.Sprintf("  ↓ %d more", len(visible)-end)))
			sb.WriteString("\n")
		}
	}
	sb.WriteString("\n")
	if top.Hint != "" {
		sb.WriteString(dimStyle.Render(top.Hint))
		sb.WriteString("\n")
	}
	if len(m.stack) == 1 && m.buildVersion != "" {
		sb.WriteString("\n")
		sb.WriteString(dimStyle.Render("Aperture " + m.buildVersion))
		sb.WriteString("\n")
	}
	return sb.String()
}

// viewportRows returns how many list rows fit inside the terminal height for
// a Filterable menu, or 0 when terminal height is unknown.
func (m *model) viewportRows(top *menu.Menu) int {
	if m.height <= 0 {
		return 0
	}
	chrome := 8
	if top.Preamble != "" {
		chrome += strings.Count(top.Preamble, "\n") + 2
	}
	if m.filtering || m.filter.value != "" {
		chrome += 2
	}
	return max(m.height-chrome, 6)
}

func menuItemMatchesFilter(it menu.MenuItem, query string) bool {
	terms := strings.Fields(strings.ToLower(query))
	if len(terms) == 0 {
		return true
	}
	hay := strings.ToLower(it.Label + " " + it.Description)
	for _, term := range terms {
		if !strings.Contains(hay, term) {
			return false
		}
	}
	return true
}

// menuLayout decides the visible order and column layout for a menu. visible
// lists the Items indices that render, skipping hidden rows (and non-matching
// rows when a Filterable menu has an active query). twoCols is true when the
// terminal is wide and the list long enough for two columns. half is the row
// count in each column, len(visible) rounded up and halved. When twoCols is
// false, half is unused.
func (m *model) menuLayout(top *menu.Menu) (visible []int, twoCols bool, half int) {
	visible = make([]int, 0, len(top.Items))
	hasZero := false
	filterQuery := ""
	if top.Filterable {
		filterQuery = m.filter.value
	}
	for i, it := range top.Items {
		if it.Hidden {
			continue
		}
		if filterQuery != "" && !menuItemMatchesFilter(it, filterQuery) {
			continue
		}
		if it.Digit == menu.DigitZero {
			hasZero = true
		}
		visible = append(visible, i)
	}
	if top.Filterable || m.width < 80 || len(visible) < 10 || hasZero {
		return visible, false, 0
	}
	tokens := assignTokens(top.Items)
	maxW := 0
	for _, i := range visible {
		it := top.Items[i]
		tok := tokens[i]
		if tok == "" {
			tok = " "
		}
		w := len("  [] ") + len(tok) + len(it.Label)
		if it.Description != "" {
			w += 2 + len(it.Description)
		}
		if w > maxW {
			maxW = w
		}
	}
	if maxW*2+4 > m.width {
		return visible, false, 0
	}
	return visible, true, (len(visible) + 1) / 2
}

// visiblePos returns i's position within visible, or -1 if i isn't there.
func visiblePos(visible []int, i int) int {
	for p, v := range visible {
		if v == i {
			return p
		}
	}
	return -1
}

// autoTokens holds the single-character keys auto-assigned to menu items in
// visible order: 1-9, then a-z, then A-Z. "0" is reserved for the DigitZero
// pin. An item that sets an explicit Shortcut keeps that key out of the pool.
var autoTokens = func() []string {
	var out []string
	for c := '1'; c <= '9'; c++ {
		out = append(out, string(c))
	}
	for c := 'a'; c <= 'z'; c++ {
		out = append(out, string(c))
	}
	for c := 'A'; c <= 'Z'; c++ {
		out = append(out, string(c))
	}
	return out
}()

// assignTokens returns one token per Items slot. Hidden or disabled items
// and items without an Action get an empty string. Items with DigitZero get
// "0"; items with Digit>0 get that digit (legacy explicit assignments).
// Everything else is auto-numbered from the autoTokens pool, skipping any
// token already claimed by an item's Shortcut or explicit Digit.
func assignTokens(items []menu.MenuItem) []string {
	tokens := make([]string, len(items))
	reserved := map[string]bool{}
	for _, it := range items {
		if it.Shortcut != "" {
			reserved[it.Shortcut] = true
		}
		if it.Digit > 0 {
			reserved[fmt.Sprintf("%d", it.Digit)] = true
		}
	}
	pool := make([]string, 0, len(autoTokens))
	for _, t := range autoTokens {
		if !reserved[t] {
			pool = append(pool, t)
		}
	}
	next := 0
	for i, it := range items {
		if it.Hidden || it.Disabled || it.Action == nil {
			continue
		}
		switch {
		case it.Digit == menu.DigitZero:
			tokens[i] = "0"
		case it.Digit > 0:
			tokens[i] = fmt.Sprintf("%d", it.Digit)
		default:
			if next < len(pool) {
				tokens[i] = pool[next]
				next++
			}
		}
	}
	return tokens
}

// menuHeader returns the one-line status banner shown above certain menus.
// The root menu shows the connected endpoint. The endpoints menu in
// preflight-failure mode shows the red "couldn't reach" banner.
func (m *model) menuHeader(top *menu.Menu) string {
	if len(m.stack) == 1 && top.Title == rootTitle {
		header := dotGreen + " Connected to " + m.endpointLabel(m.g.ActiveEndpoint())
		if n := len(m.g.Providers); n > 0 {
			header += fmt.Sprintf(" (%d providers)", n)
		}
		return m.wrapText("", header) + "\n\n"
	}
	if m.forcedToEndpoint && (top.Title == endpointsTitle || top.Title == setupGuideTitle) {
		target := m.g.ActiveEndpoint()
		if m.failedEndpoint != nil {
			target = m.failedEndpoint
		}
		header := m.wrapText("", dotRed+" Could not reach "+m.endpointLabel(target)) + "\n"
		if m.preflightErr != "" {
			header += dimStyle.Render(m.wrapText("  ", m.preflightErr)) + "\n"
		}
		if m.g.Debug {
			for _, line := range m.bridgeLogs {
				header += dimStyle.Render(m.wrapText("  ", line.String())) + "\n"
			}
		}
		return header + "\n"
	}
	return ""
}

// wrapText wraps application output before Bubble Tea's renderer sees it.
// Bubble Tea truncates over-width lines rather than wrapping them, which can
// otherwise remove the useful end of a bridge error. Continuation lines keep
// the same indentation as the first line.
func (m *model) wrapText(indent, text string) string {
	if m.width <= 0 {
		return indent + text
	}
	indentWidth := ansi.StringWidth(indent)
	if indentWidth >= m.width {
		indent = ""
		indentWidth = 0
	}
	wrapped := ansi.Wrap(text, m.width-indentWidth, "")
	return indent + strings.ReplaceAll(wrapped, "\n", "\n"+indent)
}

// --- Stack helpers ---

func (m *model) top() *menu.Menu {
	if len(m.stack) == 0 {
		return nil
	}
	return m.stack[len(m.stack)-1]
}

func (m *model) cursor() int {
	if len(m.cursors) == 0 {
		return 0
	}
	return m.cursors[len(m.cursors)-1]
}

func (m *model) setCursor(c int) {
	if len(m.cursors) == 0 {
		return
	}
	m.cursors[len(m.cursors)-1] = c
}

func (m *model) popOne() {
	if len(m.stack) <= 1 {
		return
	}
	m.clearFilter()
	m.stack = m.stack[:len(m.stack)-1]
	m.cursors = m.cursors[:len(m.cursors)-1]
}

func (m *model) popToRoot() {
	if len(m.stack) > 1 {
		m.clearFilter()
		m.stack = m.stack[:1]
		m.cursors = m.cursors[:1]
	}
}

func (m *model) resetStack(root *menu.Menu) {
	m.clearFilter()
	m.stack = []*menu.Menu{root}
	m.cursors = []int{0}
}

func (m *model) refreshEndpointsMenu() {
	m.refreshMenuByTitle(endpointsTitle, m.endpointsMenu())
}

func (m *model) refreshBridgesMenu() {
	for i := range m.stack {
		if m.stack[i].Title == "Choose a bridge" {
			m.stack[i] = m.endpointBridgeMenu()
			m.cursors[i] = 0
		}
	}
	m.refreshMenuByTitle("Bridges", m.bridgesMenu())
}

func (m *model) refreshMenuByTitle(title string, next *menu.Menu) {
	m.clearFilter()
	for i := len(m.stack) - 1; i >= 0; i-- {
		if m.stack[i].Title != title {
			continue
		}
		m.stack = m.stack[:i+1]
		m.cursors = m.cursors[:i+1]
		m.stack[i] = next
		m.cursors[i] = 0
		return
	}
	if len(m.stack) > 0 {
		m.stack[len(m.stack)-1] = next
		m.cursors[len(m.cursors)-1] = 0
		return
	}
	m.resetStack(next)
}

// --- Input step helpers ---

// promptForInput sets up the single-line text input step. initial is the
// editable starting value, empty for a blank field. onSave is invoked with the
// entered value when the user presses Enter.
func (m *model) promptForInput(title, prompt, initial string, onSave func(value string) tea.Cmd) {
	m.step = stepInput
	m.inputTitle = title
	m.inputPrompt = prompt
	m.input = textField{value: initial}
	m.inputOnSave = onSave
}

// --- Registered clients access ---

// registeredClients lists the clients the TUI shows. Tests override it.
var registeredClients = func(g *config.Global) []clients.Client {
	return clients.All(g)
}
