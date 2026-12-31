package im

import (
	"strings"
	"unicode/utf8"
)

// Markdown degrade helper. Adapters use DegradeMarkdown when a platform only
// supports plain text replies (or when the configured mode disables rich
// formats) so markdown syntax never reaches users verbatim.

// DegradeMarkdown converts a small, conservative subset of markdown into
// readable plain text: headings, emphasis, inline code fences, links and
// bullet markers.
func DegradeMarkdown(text string) string {
	s := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	inFence := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			out = append(out, line)
			continue
		}
		// Headings: "# title" -> "title".
		if strings.HasPrefix(trimmed, "#") {
			rest := strings.TrimLeft(trimmed, "#")
			if rest != "" && strings.HasPrefix(rest, " ") {
				line = strings.TrimSpace(rest)
			}
		}
		// Bullet markers "- ", "* ", "+ " -> "• ".
		if len(line) >= 2 && (line[0] == '-' || line[0] == '*' || line[0] == '+') && line[1] == ' ' {
			line = "• " + line[2:]
		}
		line = replaceMarkdownLinks(line)
		line = strings.ReplaceAll(line, "**", "")
		line = strings.ReplaceAll(line, "__", "")
		line = strings.ReplaceAll(line, "`", "")
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// replaceMarkdownLinks replaces `[label](url)` with `label (url)` preserving
// both the text and destination for plain-text readers.
func replaceMarkdownLinks(line string) string {
	var b strings.Builder
	for i := 0; i < len(line); {
		if line[i] == '[' {
			closeLabel := strings.IndexByte(line[i+1:], ']')
			if closeLabel > 0 {
				labelEnd := i + 1 + closeLabel
				if labelEnd+1 < len(line) && line[labelEnd+1] == '(' {
					closeURL := strings.IndexByte(line[labelEnd+2:], ')')
					if closeURL >= 0 {
						urlEnd := labelEnd + 2 + closeURL
						label := line[i+1 : labelEnd]
						url := line[labelEnd+2 : urlEnd]
						b.WriteString(label)
						if url != "" && url != label {
							b.WriteString(" (")
							b.WriteString(url)
							b.WriteString(")")
						}
						i = urlEnd + 1
						continue
					}
				}
			}
		}
		b.WriteByte(line[i])
		i++
	}
	return b.String()
}

// OutboundText returns the text to actually send for msg on a plain-text-only
// platform: markdown and cards are degraded to readable text and the title is
// prepended for cards.
func OutboundText(msg OutboundMessage) string {
	text := strings.TrimSpace(msg.Text)
	format := strings.ToLower(strings.TrimSpace(msg.Format))
	if format == FormatCard && strings.TrimSpace(msg.Title) != "" {
		if !strings.HasPrefix(text, strings.TrimSpace(msg.Title)) {
			text = strings.TrimSpace(msg.Title) + "\n" + text
		}
	}
	if format == FormatMarkdown || format == FormatCard {
		text = DegradeMarkdown(text)
	}
	return strings.TrimSpace(text)
}

// SplitText splits text into UTF-8 safe chunks no larger than maxBytes bytes
// when possible, preferring newline and whitespace boundaries. A maxBytes <= 0
// returns the original text as one chunk. Content is never lost: only
// trailing/leading whitespace at split boundaries is trimmed.
func SplitText(text string, maxBytes int) []string {
	if maxBytes <= 0 || len(text) <= maxBytes {
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return []string{text}
	}
	var chunks []string
	remaining := text
	for len(remaining) > maxBytes {
		// Find the largest valid UTF-8 prefix within maxBytes.
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(remaining[cut]) {
			cut--
		}
		if cut == 0 {
			_, size := utf8.DecodeRuneInString(remaining)
			cut = size
		}
		// Prefer a natural boundary in the second half of the window.
		boundary := -1
		window := remaining[:cut]
		if idx := strings.LastIndexByte(window, '\n'); idx >= cut/2 {
			boundary = idx + 1
		} else if idx := strings.LastIndexByte(window, ' '); idx >= cut/2 {
			boundary = idx + 1
		}
		if boundary > 0 {
			cut = boundary
		}
		chunk := strings.TrimRight(remaining[:cut], "\n")
		if strings.TrimSpace(chunk) != "" {
			chunks = append(chunks, chunk)
		}
		remaining = strings.TrimLeft(remaining[cut:], "\n")
	}
	if strings.TrimSpace(remaining) != "" {
		chunks = append(chunks, remaining)
	}
	return chunks
}

// DefaultMaxMessageBytes is the fallback outbound chunk size for connectors
// that do not declare a platform limit.
const DefaultMaxMessageBytes = 4096

// ConnectorMessageLimit returns the outbound text chunk size in bytes for the
// connector/config pair.
func ConnectorMessageLimit(conn Connector, cfg *ChannelConfig) int {
	if lim, ok := conn.(MessageLimiter); ok {
		if n := lim.MaxMessageBytes(cfg); n > 0 {
			return n
		}
	}
	return DefaultMaxMessageBytes
}

// MessageLimiter is an optional connector extension declaring the maximum
// outbound text payload size in bytes for a channel.
type MessageLimiter interface {
	MaxMessageBytes(cfg *ChannelConfig) int
}

// LongConnectionMode is an optional connector extension declaring whether a
// channel uses a persistent connection (Stream/WebSocket) rather than an HTTP
// callback. Channels that do not implement it use callbacks.
type LongConnectionMode interface {
	UsesLongConnection(cfg *ChannelConfig) bool
}
