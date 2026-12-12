package ui

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eugenioenko/ttt/internal/command"
	"github.com/eugenioenko/ttt/internal/i18n"
	"github.com/eugenioenko/ttt/internal/icons"
	"github.com/eugenioenko/ttt/internal/term"
	"github.com/eugenioenko/ttt/internal/textwidth"
	"github.com/eugenioenko/ttt/internal/widgets"

	"github.com/gdamore/tcell/v3"
)

type paletteMode int

const (
	paletteCommandMode paletteMode = iota
	paletteFileMode
	paletteGoToLineMode
	paletteHelpMode
	paletteSymbolMode
)

const (
	paletteMinWidth = 40
	paletteMaxWidth = 60
)

type selectDialogLayout struct {
	boxX         int
	boxY         int
	boxW         int
	boxH         int
	visibleItems int
}

type PaletteItem struct {
	Label       string
	Detail      string
	ID          string
	Description string
	Icon        icons.Name
	kind        paletteItemKind
	topicID     string
	searchText  []string
}

type PaletteFile struct {
	Rel string
	Abs string
}

type SelectDialogWidget struct {
	BaseWidget
	Commands          []command.Command
	Items             []PaletteItem
	Input             *widgets.InputWidget
	Selected          int
	scrollOffset      int
	inputX            int
	inputY            int
	mode              paletteMode
	symbolsLoading    bool
	loadingSince      time.Time
	symbolQuery       string
	symbolError       string
	symbolSource      string
	files             []PaletteFile
	filesRequested    bool
	filesLoading      bool
	helpTopics        []PaletteItem
	helpCommands      []PaletteItem
	recentCommands    []string
	activeHelpTopic   string
	helpQuery         string
	OnExecute         func(id string)
	OnOpenFile        func(path string)
	OnGoToLine        func(line int)
	OnDismiss         func()
	OnRequestFiles    func()
	OnSymbolQuery     func(query string)
	OnSymbolSelect    func(id string)
	OnSelectionChange func(id string)
	Borders           *term.BorderSet
	Icons             string

	boxX         int
	boxY         int
	boxW         int
	boxH         int
	visibleItems int
	showScroll   bool
	scrollbar    Scrollbar
	hoverRow     bool
	hoverIdx     int
	hoverX       int
	hoverY       int
}

func NewSelectDialogWidget(commands []command.Command) *SelectDialogWidget {
	p := &SelectDialogWidget{
		Commands: commands,
	}
	p.helpTopics, p.helpCommands = buildPaletteHelpItems(commands)
	p.Input = newPanelInput()
	p.Input.Config.Prefix = " "
	p.Input.SetText(">")
	p.Input.Config.OnChange = func(text string) {
		p.filter()
	}
	p.filter()
	return p
}

// NewSymbolDialogWidget creates a palette locked to symbol search: typed
// text is a server query (OnSymbolQuery), results are supplied back through
// SetSymbols in server order, and activation reports the item ID through
// OnSymbolSelect. Unlike the multi-mode palette, ">", ":" and "?" prefixes
// have no special meaning here.
func NewSymbolDialogWidget() *SelectDialogWidget {
	p := &SelectDialogWidget{mode: paletteSymbolMode}
	p.Input = newPanelInput()
	p.Input.Config.Prefix = " "
	p.Input.Config.Placeholder = i18n.Text("lsp.symbolSearchHint")
	p.Input.Config.OnChange = func(text string) {
		p.filter()
	}
	p.filter()
	return p
}

// SetSymbols replaces the symbol results and clears the loading state.
func (p *SelectDialogWidget) SetSymbols(items []PaletteItem) {
	if p.mode != paletteSymbolMode {
		return
	}
	p.Items = items
	p.hoverRow = false
	p.symbolsLoading = false
	p.loadingSince = time.Time{}
	p.symbolError = ""
	p.Selected = 0
	p.scrollOffset = 0
	p.notifySelectionChange()
}

// SetSymbolsLoading marks a symbol query in flight; the list keeps its
// previous results and shows the loading row only while the list is empty.
// The loading clock starts on the first true transition and keeps running
// across follow-up queries, so the row reads as continuous work.
func (p *SelectDialogWidget) SetSymbolsLoading(loading bool) {
	if loading && !p.symbolsLoading {
		p.loadingSince = time.Now()
	}
	if loading {
		p.symbolError = ""
	}
	if !loading {
		p.loadingSince = time.Time{}
	}
	p.symbolsLoading = loading
}

// SetSymbolSource sets the provenance marker shown at the right end of
// the input row: a grep glyph for local results (index/ripgrep
// preview), the language label (e.g. "C#") once the server reply lands.
// "" hides it.
func (p *SelectDialogWidget) SetSymbolSource(source string) {
	p.symbolSource = source
}

// SymbolSource returns the current provenance marker.
func (p *SelectDialogWidget) SymbolSource() string {
	return p.symbolSource
}

// SetSymbolError shows a query failure in the empty list row instead of
// closing the dialog, so a transient server error keeps the search context.
func (p *SelectDialogWidget) SetSymbolError(message string) {
	p.symbolError = message
}

// SymbolError returns the currently shown query failure, if any.
func (p *SelectDialogWidget) SymbolError() string {
	return p.symbolError
}

// SymbolsLoading reports whether a symbol query is in flight.
func (p *SelectDialogWidget) SymbolsLoading() bool {
	return p.symbolsLoading
}

func (p *SelectDialogWidget) SetRecentCommands(ids []string) {
	p.recentCommands = ids
	if p.mode == paletteCommandMode {
		p.filter()
	}
}

func (p *SelectDialogWidget) SetFiles(files []PaletteFile) {
	p.files = files
	p.filesLoading = false
	if p.mode == paletteFileMode {
		p.filter()
	}
}

func (p *SelectDialogWidget) Focusable() bool { return true }

func (p *SelectDialogWidget) FocusedInput() *widgets.InputWidget {
	return p.Input
}

func (p *SelectDialogWidget) CursorPosition() (int, int, bool) {
	return p.Input.CursorPosition()
}

func calculatePaletteWidth(screenWidth int) int {
	width := screenWidth * 6 / 10
	width = max(width, paletteMinWidth)
	width = min(width, paletteMaxWidth)
	return min(width, max(screenWidth-4, 1))
}

func (p *SelectDialogWidget) calculateLayout(sw, sh int) selectDialogLayout {
	boxW := calculatePaletteWidth(sw)
	if p.mode == paletteSymbolMode {
		// Symbol rows carry long paths like the implementations popup;
		// give them its size (90 wide, taller list) instead of the
		// narrower command-palette box.
		boxW = min(90, max(sw-4, 1))
		boxW = max(boxW, min(paletteMinWidth, max(sw-4, 1)))
	}
	var boxH int
	if p.mode == paletteGoToLineMode {
		boxH = 3
	} else {
		maxItems := 10
		if p.mode == paletteSymbolMode {
			maxItems = 18
		}
		chromeRows := 4
		if p.mode == paletteHelpMode {
			// Help reserves one divider and one detail row beneath the list.
			chromeRows += 2
		}
		itemRows := len(p.Items)
		if p.mode == paletteFileMode && p.filesLoading {
			itemRows = 1
		}
		if p.mode == paletteSymbolMode && len(p.Items) == 0 && (p.symbolsLoading || strings.TrimSpace(p.symbolQuery) != "") {
			itemRows = 1
		}
		if p.mode == paletteHelpMode && p.helpQuery != "" && itemRows == 0 {
			itemRows = 1
		}
		boxH = chromeRows + itemRows
		if boxH > maxItems+chromeRows {
			boxH = maxItems + chromeRows
		}
	}
	if boxH > sh-2 {
		boxH = sh - 2
	}

	visibleItems := 0
	if p.mode != paletteGoToLineMode {
		visibleItems = boxH - 4
		if p.mode == paletteHelpMode {
			visibleItems -= 2
		}
	}

	return selectDialogLayout{
		boxX:         (sw - boxW) / 2,
		boxY:         2,
		boxW:         boxW,
		boxH:         boxH,
		visibleItems: visibleItems,
	}
}

func (p *SelectDialogWidget) Render(surface Surface) {
	sw, sh := surface.Size()
	layout := p.calculateLayout(sw, sh)
	boxX := layout.boxX
	boxY := layout.boxY
	boxW := layout.boxW
	boxH := layout.boxH

	p.boxX = boxX
	p.boxY = boxY
	p.boxW = boxW
	p.boxH = boxH

	b := term.DoubleBorderSet()
	if p.Borders != nil {
		b = *p.Borders
	}
	surface.DrawBorder(boxX, boxY, boxW, boxH, b, term.StyleBorder)

	surface.ClearRect(boxX+1, boxY+1, boxW-2, boxH-2, term.StyleDefault)

	p.inputX = boxX + 1
	p.inputY = boxY + 1
	inputW := boxW - 2
	if p.mode == paletteSymbolMode && p.symbolSource != "" {
		inputW -= textwidth.String(p.symbolSource) + 1
	}
	renderPanelInput(surface, p.Input, p.inputX, p.inputY, inputW)
	if p.mode == paletteSymbolMode && p.symbolSource != "" {
		w := textwidth.String(p.symbolSource)
		surface.DrawText(boxX+boxW-2-w, p.inputY, p.symbolSource, boxX+boxW-1, term.StyleMuted)
	}

	if p.mode == paletteGoToLineMode {
		p.visibleItems = layout.visibleItems
		p.showScroll = false
		return
	}

	for x := boxX + 1; x < boxX+boxW-1; x++ {
		surface.SetCell(x, boxY+2, term.Cell{Ch: b.Horizontal, Style: term.StyleBorder})
	}

	visibleItems := layout.visibleItems
	p.visibleItems = visibleItems
	p.ensureVisible(visibleItems)
	showScroll := len(p.Items) > visibleItems
	p.showScroll = showScroll
	contentRight := boxX + boxW - 1
	if showScroll {
		contentRight--
	}

	if showScroll {
		p.scrollbar.Height = visibleItems
		p.scrollbar.TotalItems = len(p.Items)
		p.scrollbar.TopItem = p.scrollOffset
		p.scrollbar.X = boxX + boxW - 2
		p.scrollbar.Y = boxY + 3
	}

	hoverTip := ""
	for i := 0; i < visibleItems && p.scrollOffset+i < len(p.Items); i++ {
		y := boxY + 3 + i
		idx := p.scrollOffset + i
		item := p.Items[idx]

		style := term.StylePaletteItem
		if idx == p.Selected {
			style = term.StylePaletteSelected
		}

		surface.ClearRect(boxX+1, y, contentRight-boxX-1, 1, style)
		if tip := p.renderItemRow(surface, y, contentRight, item, style, idx == p.Selected); idx == p.hoverIdx {
			hoverTip = tip
		}
	}
	if p.mode == paletteFileMode && p.filesLoading && visibleItems > 0 {
		surface.DrawText(boxX+2, boxY+3, i18n.Text("general.loading"), contentRight-1, term.StyleMuted)
	}
	if p.mode == paletteSymbolMode && len(p.Items) == 0 && visibleItems > 0 {
		if p.symbolsLoading {
			elapsed := time.Since(p.loadingSince)
			text := string(widgets.SpinnerRune(elapsed)) + " " + i18n.Text("general.loading")
			surface.DrawText(boxX+2, boxY+3, text, contentRight-1, term.StyleMuted)
		} else if p.symbolError != "" {
			surface.DrawText(boxX+2, boxY+3, p.symbolError, contentRight-1, term.StyleDanger)
		} else if strings.TrimSpace(p.symbolQuery) != "" {
			surface.DrawText(boxX+2, boxY+3, i18n.Text("status.noWorkspaceSymbolsFound"), contentRight-1, term.StyleMuted)
		}
	}
	// A refresh over an already populated list shows only the spinner, on
	// the divider row, so the results stay put and the box never resizes.
	if p.mode == paletteSymbolMode && p.symbolsLoading && len(p.Items) > 0 && boxW > 4 {
		surface.SetCell(boxX+boxW-2, boxY+2, term.Cell{Ch: widgets.SpinnerRune(time.Since(p.loadingSince)), Style: term.StyleMuted})
	}
	if p.mode == paletteSymbolMode && p.symbolError != "" && len(p.Items) > 0 {
		surface.DrawText(boxX+2, boxY+2, p.symbolError, contentRight-1, term.StyleDanger)
	}
	if p.mode == paletteHelpMode && p.helpQuery != "" && len(p.Items) == 0 && visibleItems > 0 {
		y := boxY + 3
		message := i18n.Format("selectdialog.noHelpEntriesMatch", i18n.Args{"query": fmt.Sprintf("%q", p.helpQuery)})
		surface.DrawText(boxX+2, y, message, contentRight-1, term.StyleMuted)
	}

	if showScroll {
		p.scrollbar.Render(surface, p.scrollbar.X, p.scrollbar.Y)
	}

	if p.mode == paletteHelpMode {
		dividerY := boxY + boxH - 3
		for x := boxX + 1; x < boxX+boxW-1; x++ {
			surface.SetCell(x, dividerY, term.Cell{Ch: b.Horizontal, Style: term.StyleBorder})
		}
		detailY := boxY + boxH - 2
		surface.ClearRect(boxX+1, detailY, boxW-2, 1, term.StyleDefault)
		if p.Selected >= 0 && p.Selected < len(p.Items) {
			description := p.Items[p.Selected].Description
			surface.DrawText(boxX+2, detailY, description, boxX+boxW-2, term.StyleMuted)
		} else if p.helpQuery != "" {
			surface.DrawText(boxX+2, detailY, i18n.Text("selectdialog.tryForAllCommands"), boxX+boxW-2, term.StyleMuted)
		}
	}

	if p.hoverRow && hoverTip != "" {
		p.drawHoverTip(surface, hoverTip, b)
	}
}

// trackHover records the result row under a mouse-motion position (or
// clears it when the cursor is not over a row).
func (p *SelectDialogWidget) trackHover(mx, my int) {
	p.hoverRow = false
	itemsStartY := p.boxY + 3
	if p.visibleItems > 0 && my >= itemsStartY && my < itemsStartY+p.visibleItems {
		idx := p.scrollOffset + (my - itemsStartY)
		if idx >= 0 && idx < len(p.Items) {
			p.hoverRow = true
			p.hoverIdx = idx
			p.hoverX = mx
			p.hoverY = my
		}
	}
}

// drawHoverTip shows the hovered row's full text when the row itself had
// to truncate it (a long symbol path), anchored at the mouse position.
func (p *SelectDialogWidget) drawHoverTip(surface Surface, tip string, b term.BorderSet) {
	sw, sh := surface.Size()
	if sw < 8 || sh < 4 {
		return
	}
	if w := textwidth.String(tip) + 4; w > sw-2 {
		tip = TruncateLeft(tip, sw-4)
	}
	w := textwidth.String(tip) + 4
	x := p.hoverX + 2
	if x+w > sw {
		x = p.hoverX - w - 1
	}
	if x < 0 {
		x = 0
	}
	y := p.hoverY + 1
	if y+3 > sh {
		y = p.hoverY - 3
	}
	if y < 0 {
		y = 0
	}
	surface.DrawBorder(x, y, w, 3, b, term.StyleBorder)
	surface.ClearRect(x+1, y+1, w-2, 1, term.StylePaletteItem)
	surface.DrawText(x+2, y+1, tip, x+w-2, term.StylePaletteItem)
}

// renderItemRow draws one result row and returns the text hidden by
// truncation (label and/or detail), or "" when the row fits entirely.
func (p *SelectDialogWidget) renderItemRow(surface Surface, y, contentRight int, item PaletteItem, style term.Style, selected bool) string {
	detail := item.Detail
	detailStyle := term.StyleMuted
	if selected {
		detailStyle = style
	}

	// Help commands reserve room for their derived shortcut. Other modes keep
	// their existing preference for the complete label and add detail only if it
	// fits after the columns DrawText actually consumed.
	if p.mode == paletteHelpMode && item.kind == paletteCommandItem && detail != "" {
		detailW := textwidth.String(detail)
		detailX := contentRight - 1 - detailW
		if detailX > p.boxX+4 {
			surface.DrawText(p.boxX+2, y, item.Label, detailX-2, style)
			surface.DrawText(detailX, y, detail, contentRight-1, detailStyle)
			return ""
		}
	}

	labelX := p.boxX + 2
	if p.mode == paletteFileMode {
		labelX = drawFileIcon(surface, labelX, y, contentRight-1, fileIconRender{
			mode: p.Icons, path: item.ID, bgStyle: style, selected: selected,
		})
	}
	if p.mode == paletteSymbolMode && item.Icon != "" {
		surface.SetCell(labelX, y, term.Cell{Ch: icons.Rune(item.Icon), Style: style})
		labelX += 2
	}
	labelTruncated := textwidth.String(item.Label) > contentRight-1-labelX
	labelEnd := surface.DrawText(labelX, y, item.Label, contentRight-1, style)
	tooltip := ""
	if labelTruncated {
		tooltip = item.Label
	}
	if detail == "" {
		return tooltip
	}
	availStart := labelEnd + 3
	availW := contentRight - 1 - availStart
	if availW <= 0 {
		if tooltip != "" {
			tooltip += "  "
		}
		return tooltip + detail
	}
	if textwidth.String(detail) > availW {
		if tooltip != "" {
			tooltip += "  "
		}
		tooltip += detail
	}
	detail = TruncateLeft(detail, availW)
	detailX := contentRight - 1 - textwidth.String(detail)
	surface.DrawText(detailX, y, detail, contentRight-1, detailStyle)
	return tooltip
}

// TruncateLeft keeps the end of s within availW columns, marking the cut with "…".
func TruncateLeft(detail string, availW int) string {
	if textwidth.String(detail) <= availW {
		return detail
	}
	runes := []rune(detail)
	tailW := 0
	i := len(runes)
	for i > 0 {
		width := textwidth.Rune(runes[i-1])
		if tailW+width > availW-1 {
			break
		}
		tailW += width
		i--
	}
	return "…" + string(runes[i:])
}

func (p *SelectDialogWidget) HandleEvent(ev tcell.Event) EventResult {
	if result := handleInputDrag(ev, p.Input); result != EventIgnored {
		return result
	}
	if mev, ok := ev.(*tcell.EventMouse); ok {
		btn := mev.Buttons()
		mx, my := mev.Position()

		if p.showScroll {
			if newTop, consumed := p.scrollbar.HandleEvent(ev); consumed {
				p.scrollOffset = newTop
				if p.Selected < p.scrollOffset {
					p.Selected = p.scrollOffset
					p.notifySelectionChange()
				} else if p.visibleItems > 0 && p.Selected >= p.scrollOffset+p.visibleItems {
					p.Selected = p.scrollOffset + p.visibleItems - 1
					if p.Selected >= len(p.Items) {
						p.Selected = len(p.Items) - 1
					}
					p.notifySelectionChange()
				}
				if p.scrollbar.IsDragging() {
					return EventCaptured
				}
				return EventConsumed
			}
			if p.scrollbar.IsDragging() {
				return EventCaptured
			}
		}

		if btn == tcell.ButtonNone {
			p.trackHover(mx, my)
			return EventConsumed
		}
		p.hoverRow = false

		if btn&tcell.WheelUp != 0 {
			if p.Selected > 0 {
				p.Selected--
				p.notifySelectionChange()
			}
			return EventConsumed
		}
		if btn&tcell.WheelDown != 0 {
			if p.Selected < len(p.Items)-1 {
				p.Selected++
				p.notifySelectionChange()
			}
			return EventConsumed
		}

		if btn&tcell.Button1 != 0 {
			inBox := mx >= p.boxX && mx < p.boxX+p.boxW && my >= p.boxY && my < p.boxY+p.boxH
			if !inBox {
				if p.OnDismiss != nil {
					p.OnDismiss()
				}
				return EventConsumed
			}

			if my == p.inputY {
				return p.Input.HandleEvent(mev)
			}

			itemsStartY := p.boxY + 3
			if p.visibleItems > 0 && my >= itemsStartY && my < itemsStartY+p.visibleItems {
				clickedIdx := p.scrollOffset + (my - itemsStartY)
				if clickedIdx >= 0 && clickedIdx < len(p.Items) {
					p.Selected = clickedIdx
					p.activateItem(p.Items[p.Selected])
				}
			}
		}

		return EventConsumed
	}

	kev, ok := ev.(*tcell.EventKey)
	if !ok {
		return EventConsumed
	}

	switch kev.Key() {
	case tcell.KeyEscape:
		if p.mode == paletteHelpMode && p.activeHelpTopic != "" {
			p.activeHelpTopic = ""
			p.Input.SetText("?")
			return EventConsumed
		}
		if p.OnDismiss != nil {
			p.OnDismiss()
		}
	case tcell.KeyEnter:
		if p.mode == paletteGoToLineMode {
			if p.OnGoToLine != nil {
				text := strings.TrimPrefix(p.Input.Text(), ":")
				if n, err := strconv.Atoi(text); err == nil {
					if n < 1 {
						n = 1
					}
					p.OnGoToLine(n)
				}
			}
		} else if p.Selected >= 0 && p.Selected < len(p.Items) {
			p.activateItem(p.Items[p.Selected])
		}
	case tcell.KeyUp:
		if p.Selected > 0 {
			p.Selected--
		} else if len(p.Items) > 0 {
			p.Selected = len(p.Items) - 1
		}
		p.notifySelectionChange()
	case tcell.KeyDown:
		if p.Selected < len(p.Items)-1 {
			p.Selected++
		} else {
			p.Selected = 0
		}
		p.notifySelectionChange()
	default:
		if kev.Key() == tcell.KeyRune && kev.Str() == "?" && p.mode == paletteCommandMode && p.Input.Text() == ">" {
			p.Input.SetText("?")
			return EventConsumed
		}
		p.Input.HandleEvent(ev)
	}

	return EventConsumed
}

func (p *SelectDialogWidget) activateItem(item PaletteItem) {
	if p.mode == paletteHelpMode {
		if item.kind == paletteHelpTopicItem {
			p.activeHelpTopic = item.topicID
			p.Input.SetText("?")
			return
		}
		if p.OnExecute != nil {
			p.OnExecute(item.ID)
		}
		return
	}
	if p.mode == paletteSymbolMode {
		if p.OnSymbolSelect != nil {
			p.OnSymbolSelect(item.ID)
		}
		return
	}
	if p.mode == paletteCommandMode {
		if p.OnExecute != nil {
			p.OnExecute(item.ID)
		}
		return
	}
	if p.OnOpenFile != nil {
		p.OnOpenFile(item.ID)
	}
}

func (p *SelectDialogWidget) ensureVisible(visibleItems int) {
	if visibleItems <= 0 {
		return
	}
	if p.Selected < p.scrollOffset {
		p.scrollOffset = p.Selected
	}
	if p.Selected >= p.scrollOffset+visibleItems {
		p.scrollOffset = p.Selected - visibleItems + 1
	}
}

func (p *SelectDialogWidget) notifySelectionChange() {
	if p.OnSelectionChange != nil && p.Selected >= 0 && p.Selected < len(p.Items) {
		p.OnSelectionChange(p.Items[p.Selected].ID)
	}
}

func (p *SelectDialogWidget) filter() {
	text := p.Input.Text()
	if p.mode == paletteSymbolMode {
		p.symbolQuery = text
		if p.OnSymbolQuery != nil {
			p.OnSymbolQuery(text)
		}
		p.notifySelectionChange()
		return
	}
	if strings.HasPrefix(text, ">") {
		p.mode = paletteCommandMode
		p.activeHelpTopic = ""
		query := strings.TrimLeft(text[1:], " ")
		p.filterCommands(query)
	} else if strings.HasPrefix(text, ":") {
		p.mode = paletteGoToLineMode
		p.activeHelpTopic = ""
		p.Items = nil
		p.Selected = 0
		p.scrollOffset = 0
	} else if strings.HasPrefix(text, "?") {
		p.mode = paletteHelpMode
		query := strings.TrimSpace(text[1:])
		p.filterHelp(query)
	} else {
		p.mode = paletteFileMode
		p.activeHelpTopic = ""
		if !p.filesRequested && p.OnRequestFiles != nil {
			p.filesRequested = true
			p.filesLoading = true
			p.OnRequestFiles()
		}
		p.filterFiles(text)
	}
	p.notifySelectionChange()
}

func (p *SelectDialogWidget) filterHelp(query string) {
	p.helpQuery = query
	if p.activeHelpTopic != "" {
		topic, ok := paletteHelpTopicByID(p.activeHelpTopic)
		if !ok {
			p.activeHelpTopic = ""
		} else {
			candidates := make([]PaletteItem, 0, len(p.helpCommands))
			for _, item := range p.helpCommands {
				if paletteTopicMatchesCommand(topic, item) {
					candidates = append(candidates, item)
				}
			}
			p.Items = filterPaletteHelpCandidates(query, candidates)
			p.Selected = 0
			p.scrollOffset = 0
			return
		}
	}

	if query == "" {
		p.Items = append(p.Items[:0], p.helpTopics...)
	} else {
		candidates := make([]PaletteItem, 0, len(p.helpTopics)+len(p.helpCommands))
		candidates = append(candidates, p.helpTopics...)
		candidates = append(candidates, p.helpCommands...)
		p.Items = filterPaletteHelpCandidates(query, candidates)
	}
	p.Selected = 0
	p.scrollOffset = 0
}

func filterPaletteHelpCandidates(query string, candidates []PaletteItem) []PaletteItem {
	if query == "" {
		return append([]PaletteItem(nil), candidates...)
	}
	type scored struct {
		item  PaletteItem
		score int
	}
	matches := make([]scored, 0, len(candidates))
	bestScore := 0
	for _, item := range candidates {
		if ok, score := scorePaletteHelpItem(query, item); ok {
			matches = append(matches, scored{item: item, score: score})
			if score > bestScore {
				bestScore = score
			}
		}
	}
	relevanceFloor := bestScore * paletteHelpRelativeNumerator / paletteHelpRelativeDenominator
	if relevanceFloor < paletteHelpScoreFloor {
		relevanceFloor = paletteHelpScoreFloor
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return matches[i].score > matches[j].score
	})
	items := make([]PaletteItem, 0, len(matches))
	for _, match := range matches {
		if match.score >= relevanceFloor {
			items = append(items, match.item)
		}
	}
	return items
}

func (p *SelectDialogWidget) filterCommands(query string) {
	p.Items = nil
	if query == "" {
		for _, cmd := range p.commandsRecentFirst() {
			p.Items = append(p.Items, PaletteItem{
				Label:  cmd.PaletteTitle(),
				Detail: cmd.Shortcut,
				ID:     cmd.ID,
			})
		}
	} else {
		type scored struct {
			item  PaletteItem
			score int
		}
		var matches []scored
		for _, cmd := range p.Commands {
			bestOk, bestScore := fuzzyMatch(query, cmd.Title)
			if ok, score := fuzzyMatch(query, cmd.PaletteTitle()); ok && (!bestOk || score > bestScore) {
				bestOk, bestScore = true, score
			}
			for _, kw := range cmd.Keywords {
				if ok, score := fuzzyMatch(query, kw); ok {
					penalized := score / 2
					if !bestOk || penalized > bestScore {
						bestOk = true
						bestScore = penalized
					}
				}
			}
			if bestOk {
				matches = append(matches, scored{
					item: PaletteItem{
						Label:  cmd.PaletteTitle(),
						Detail: cmd.Shortcut,
						ID:     cmd.ID,
					},
					score: bestScore,
				})
			}
		}
		sort.Slice(matches, func(i, j int) bool {
			return matches[i].score > matches[j].score
		})
		for _, m := range matches {
			p.Items = append(p.Items, m.item)
		}
	}
	p.Selected = 0
	p.scrollOffset = 0
}

func (p *SelectDialogWidget) commandsRecentFirst() []command.Command {
	if len(p.recentCommands) == 0 {
		return p.Commands
	}
	ordered := make([]command.Command, 0, len(p.Commands))
	recent := make(map[string]bool, len(p.recentCommands))
	for _, id := range p.recentCommands {
		if recent[id] {
			continue
		}
		for _, cmd := range p.Commands {
			if cmd.ID == id {
				ordered = append(ordered, cmd)
				recent[id] = true
				break
			}
		}
	}
	for _, cmd := range p.Commands {
		if !recent[cmd.ID] {
			ordered = append(ordered, cmd)
		}
	}
	return ordered
}

func (p *SelectDialogWidget) filterFiles(query string) {
	p.Items = fuzzyFilterFiles(p.files, query, 100)
	p.Selected = 0
	p.scrollOffset = 0
}

func (p *SelectDialogWidget) CancelPointerCapture() bool { return cancelInputDrags(p.Input) }

func (p *SelectDialogWidget) OwnsPointerCapture() bool {
	return ownsInputDrag(p.Input) || p.scrollbar.IsDragging()
}
