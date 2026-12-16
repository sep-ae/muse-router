package discord

import (
	"fmt"
	"regexp"
	"strings"

	"muse-router/internal/store"
)

const MaxDiscordChars = 1900

var (
	// Matches Markdown links [label](https://...) where URL is not already wrapped in <...>.
	reMarkdownLink = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)\s<>]+)\)`)
	// Matches any URL (including already-wrapped or markdown ones) so we can inspect context in Go.
	reAnyURL = regexp.MustCompile(`https?://[^\s<>)\]]+`)
)

// SanitizeExternalLinks converts bare and markdown URLs into Discord embed-suppressed
// angle-bracket links (<https://...>) so external news/chart links never spawn giant preview cards.
func SanitizeExternalLinks(text string) string {
	if !strings.Contains(text, "http://") && !strings.Contains(text, "https://") {
		return text
	}

	// Step 1: Convert [Judul](https://example.com) -> [Judul](<https://example.com>)
	out := reMarkdownLink.ReplaceAllString(text, "[$1](<$2>)")

	// Step 2: Wrap remaining bare URLs in <https://...> without touching ones already inside <...>.
	var b strings.Builder
	last := 0
	for _, loc := range reAnyURL.FindAllStringIndex(out, -1) {
		start, end := loc[0], loc[1]
		b.WriteString(out[last:start])

		urlStr := out[start:end]
		// Trim trailing punctuation accidentally glued to the URL.
		trimmedPunct := ""
		for len(urlStr) > 0 {
			lastCh := urlStr[len(urlStr)-1]
			if lastCh == '.' || lastCh == ',' || lastCh == ';' || lastCh == ':' {
				trimmedPunct = string(lastCh) + trimmedPunct
				urlStr = urlStr[:len(urlStr)-1]
			} else {
				break
			}
		}

		alreadyWrapped := start > 0 && out[start-1] == '<'
		if alreadyWrapped {
			b.WriteString(urlStr)
		} else {
			b.WriteString("<")
			b.WriteString(urlStr)
			b.WriteString(">")
		}
		b.WriteString(trimmedPunct)
		last = end
	}
	b.WriteString(out[last:])
	return b.String()
}

// FormatCleanDeliverable normalizes final reviewer output for #review:
// trims whitespace, suppresses all external link embeds, and ensures links appear cleanly.
func FormatCleanDeliverable(taskID, title, body string, sources []string) string {
	var b strings.Builder
	if title != "" {
		fmt.Fprintf(&b, "**%s**", strings.TrimSpace(title))
		if taskID != "" {
			fmt.Fprintf(&b, " (`%s`)", taskID)
		}
		b.WriteString("\n\n")
	} else if taskID != "" {
		fmt.Fprintf(&b, "**Hasil `%s`**\n\n", taskID)
	}

	cleanBody := strings.TrimSpace(SanitizeExternalLinks(body))
	if cleanBody != "" {
		b.WriteString(cleanBody)
	}

	if len(sources) > 0 {
		b.WriteString("\n\n**Sumber:**\n")
		for _, src := range sources {
			s := strings.TrimSpace(src)
			if s == "" {
				continue
			}
			s = strings.TrimLeft(s, "-*• ")
			b.WriteString("- ")
			b.WriteString(SanitizeExternalLinks(s))
			b.WriteString("\n")
		}
	}
	return ClampRaw(strings.TrimSpace(b.String()), MaxDiscordChars)
}

// ClampLines joins header + lines + footer safely under Discord's 2000-character limit.
func ClampLines(header string, lines []string, footer string) string {
	var b strings.Builder
	if header != "" {
		b.WriteString(header)
		if !strings.HasSuffix(header, "\n") {
			b.WriteString("\n")
		}
	}
	hidden := 0
	limit := MaxDiscordChars - len(footer) - 80
	if limit < 400 {
		limit = 400
	}
	for _, line := range lines {
		entry := line
		if !strings.HasSuffix(entry, "\n") {
			entry += "\n"
		}
		if b.Len()+len(entry) > limit {
			hidden++
			continue
		}
		b.WriteString(entry)
	}
	if hidden > 0 {
		fmt.Fprintf(&b, "…dan %d baris lainnya (tersimpan di database).\n", hidden)
	}
	if footer != "" {
		b.WriteString(footer)
	}
	return strings.TrimSpace(b.String())
}

// ClampRaw safely truncates any raw message by UTF-8 runes so it never exceeds maxBytes.
func ClampRaw(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// Step down safely by runes.
	out := store.TruncateRunes(s, maxBytes-10)
	for len(out) > maxBytes && len(out) > 10 {
		runes := []rune(out)
		out = string(runes[:len(runes)-20]) + "…"
	}
	return out
}

// MessageURL builds a Discord jump URL when guildID, channelID, and messageID are available.
func MessageURL(guildID, channelID, messageID string) string {
	if guildID == "" || channelID == "" || messageID == "" {
		return ""
	}
	return fmt.Sprintf("https://discord.com/channels/%s/%s/%s", guildID, channelID, messageID)
}
