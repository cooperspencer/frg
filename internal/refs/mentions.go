package refs

import (
	"regexp"
	"slices"
	"strings"
)

// MaxMentions bounds how many people one text can notify.
const MaxMentions = 20

// mention is @name where a word can start. What follows it is checked apart, as
// it can be the start of the next one.
var mention = regexp.MustCompile(`(?:^|[\s\x00(\[{<>,;:"'*~|])@([A-Za-z0-9_](?:[A-Za-z0-9_.-]{0,62}[A-Za-z0-9_])?)`)

// findMentions returns where the names in text are, with their @.
func findMentions(text string) (out [][2]int) {
	for _, m := range mention.FindAllStringSubmatchIndex(text, -1) {
		if rest := text[m[3]:]; rest != "" {
			if c := rest[0]; c == '@' || c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
				continue // an address, or longer than names can be
			}
			if len(rest) > 1 && rest[0] == '/' && rest[1] != '@' && rest[1] != ' ' {
				continue // a package: @types/node
			}
		}
		out = append(out, [2]int{m[2] - 1, m[3]})
	}
	return out
}

// Mentions returns the names that a text mentions as @name, without the @, in
// its order. What is code, a quote, struck out or an HTML comment doesn't count.
func Mentions(body string) []string {
	if !strings.Contains(body, "@") {
		return nil
	}
	text := prose(body)
	var out []string
	for _, m := range findMentions(text) {
		name := text[m[0]+1 : m[1]]
		if slices.ContainsFunc(out, func(o string) bool { return strings.EqualFold(o, name) }) {
			continue
		}
		if out = append(out, name); len(out) == MaxMentions {
			break
		}
	}
	return out
}
