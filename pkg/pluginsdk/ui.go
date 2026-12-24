// Copyright 2026 The Marusya-Gemini Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package pluginsdk

// UINode is a declarative UI widget rendered natively by the admin panel.
// Construct nodes using the UI* helpers (UICard, UIRow, UIButton, UIForm, ...).
type UINode struct {
	Kind        string         `json:"kind"`
	Title       string         `json:"title,omitempty"`
	Text        string         `json:"text,omitempty"`
	Label       string         `json:"label,omitempty"`
	Name        string         `json:"name,omitempty"`
	Value       string         `json:"value,omitempty"`
	Placeholder string         `json:"placeholder,omitempty"`
	Tone        string         `json:"tone,omitempty"`    // "ok", "warn", "error", "info"
	Variant     string         `json:"variant,omitempty"` // "primary", "tonal", "outlined", "text"
	Action      string         `json:"action,omitempty"`
	Values      map[string]any `json:"values,omitempty"`
	Checked     bool           `json:"checked,omitempty"`
	Disabled    bool           `json:"disabled,omitempty"`
	Small       bool           `json:"small,omitempty"`
	Copyable    bool           `json:"copyable,omitempty"`
	Cols        int            `json:"cols,omitempty"`
	Rows        int            `json:"rows,omitempty"`
	Items       []string       `json:"items,omitempty"`
	Options     []UIOption     `json:"options,omitempty"`
	Children    []UINode       `json:"children,omitempty"`
}

// UIOption is one choice inside a [UISelect] widget.
type UIOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// UIOpt customizes a [UINode].
type UIOpt func(*UINode)

// UIPrimary styles a button as primary filled.
func UIPrimary() UIOpt { return func(n *UINode) { n.Variant = "primary" } }

// UITonal styles a button as tonal.
func UITonal() UIOpt { return func(n *UINode) { n.Variant = "tonal" } }

// UIOutlined styles a button as outlined.
func UIOutlined() UIOpt { return func(n *UINode) { n.Variant = "outlined" } }

// UISmall makes a button compact.
func UISmall() UIOpt { return func(n *UINode) { n.Small = true } }

// UIDisabled disables a button or input.
func UIDisabled() UIOpt { return func(n *UINode) { n.Disabled = true } }

// UIValues attaches static payload fields sent with a button action.
func UIValues(v map[string]any) UIOpt { return func(n *UINode) { n.Values = v } }

// UICard groups widgets inside a native Material 3 card.
func UICard(title string, children ...UINode) UINode {
	return UINode{Kind: "card", Title: title, Children: children}
}

// UIRow lays out children horizontally with wrapping.
func UIRow(children ...UINode) UINode {
	return UINode{Kind: "row", Children: children}
}

// UIGrid lays out children in a responsive multi-column grid (2 or 3 columns).
func UIGrid(cols int, children ...UINode) UINode {
	if cols < 2 {
		cols = 2
	}
	return UINode{Kind: "grid", Cols: cols, Children: children}
}

// UIDetails creates a collapsible disclosure section.
func UIDetails(summary string, children ...UINode) UINode {
	return UINode{Kind: "details", Title: summary, Children: children}
}

// UIDivider draws a subtle horizontal separator.
func UIDivider() UINode { return UINode{Kind: "divider"} }

// UIHeading renders a section heading.
func UIHeading(text string) UINode { return UINode{Kind: "heading", Text: text} }

// UIText renders body text.
func UIText(text string) UINode { return UINode{Kind: "text", Text: text} }

// UIMuted renders secondary muted text.
func UIMuted(text string) UINode { return UINode{Kind: "muted", Text: text} }

// UIBadge renders a status pill; tone is "ok", "warn", "error", "info", or "".
func UIBadge(text, tone string) UINode { return UINode{Kind: "badge", Text: text, Tone: tone} }

// UIAlert renders an inline status banner; tone is "ok", "warn", "error", or "info".
func UIAlert(text, tone string) UINode { return UINode{Kind: "alert", Text: text, Tone: tone} }

// UICode renders a highlighted monospace block with an optional Copy button.
func UICode(label, value string, copyable bool) UINode {
	return UINode{Kind: "code", Label: label, Value: value, Copyable: copyable}
}

// UIChips renders a horizontal list of compact tags.
func UIChips(items ...string) UINode { return UINode{Kind: "chips", Items: items} }

// UIKV renders a label/value metadata row.
func UIKV(label, value string) UINode { return UINode{Kind: "kv", Label: label, Value: value} }

// UIButton renders an interactive button that invokes action on click.
func UIButton(label, action string, opts ...UIOpt) UINode {
	n := UINode{Kind: "button", Label: label, Action: action}
	for _, opt := range opts {
		if opt != nil {
			opt(&n)
		}
	}
	return n
}

// UIForm wraps input widgets and submits their values to action.
func UIForm(action, submitLabel string, children ...UINode) UINode {
	return UINode{Kind: "form", Action: action, Label: submitLabel, Children: children}
}

// UIInput renders a single-line text input inside a form.
func UIInput(name, label, placeholder, value string) UINode {
	return UINode{Kind: "input", Name: name, Label: label, Placeholder: placeholder, Value: value}
}

// UIPassword renders a masked password input inside a form.
func UIPassword(name, label, placeholder string) UINode {
	return UINode{Kind: "password", Name: name, Label: label, Placeholder: placeholder}
}

// UITextarea renders a multi-line text input inside a form.
func UITextarea(name, label, placeholder, value string, rows int) UINode {
	return UINode{Kind: "textarea", Name: name, Label: label, Placeholder: placeholder, Value: value, Rows: rows}
}

// UISelect renders a dropdown select inside a form.
func UISelect(name, label, value string, options ...UIOption) UINode {
	return UINode{Kind: "select", Name: name, Label: label, Value: value, Options: options}
}

// UICheckbox renders a toggle checkbox inside a form.
func UICheckbox(name, label string, checked bool) UINode {
	return UINode{Kind: "checkbox", Name: name, Label: label, Checked: checked}
}

// HTMLPageContent holds raw HTML, CSS, and JS for a sandboxed custom admin page.
type HTMLPageContent struct {
	HTML   string
	Style  string
	Script string
}
