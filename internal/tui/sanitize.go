package tui

import (
	"io"
	"strings"
)

const maxSGRParams = 64

type sanState int

const (
	sanGround sanState = iota
	sanC2
	sanEsc
	sanEscInter
	sanCSI
	sanOSC
	sanStr
	sanOSCEsc
	sanStrEsc
	sanOSCC2
	sanStrC2
)

// Sanitizer is a streaming ECMA-48 / VT100 escape sequence filter.
//
// When allowSGR is false, it strips all ANSI/VT escape sequences (CSI, OSC,
// DCS, SOS, PM, APC, 2-byte/nF ESC sequences, UTF-8 C1 controls) as well as
// C0 control characters (except \n and \t) and DEL.
//
// When allowSGR is true, it preserves valid SGR color/attribute sequences
// (\x1b[<0-9;:>m) while stripping every other escape sequence and control
// character.
type Sanitizer struct {
	w        io.Writer
	allowSGR bool
	st       sanState
	csiBuf   []byte
	csiOK    bool
}

// NewTextSanitizer wraps w so only printable text, \n, and \t pass through.
func NewTextSanitizer(w io.Writer) *Sanitizer {
	return &Sanitizer{w: w, allowSGR: false}
}

// NewSGRSanitizer wraps w so printable text, \n, \t, and valid SGR (\x1b[...m)
// sequences pass through while all other terminal escapes and controls are
// stripped (including across Write chunk boundaries).
func NewSGRSanitizer(w io.Writer) *Sanitizer {
	return &Sanitizer{w: w, allowSGR: true}
}

// SanitizeText removes all terminal escape sequences and control characters
// (except \n and \t) from s.
func SanitizeText(s string) string {
	if !needsSanitize(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	NewTextSanitizer(&b).Write([]byte(s))
	return b.String()
}

// SanitizeLine is like SanitizeText and also collapses \n and \t into single
// spaces for single-line UI fields (titles, descriptions, commit subjects).
func SanitizeLine(s string) string {
	s = SanitizeText(s)
	if strings.ContainsAny(s, "\n\t") {
		s = strings.NewReplacer("\n", " ", "\t", " ").Replace(s)
	}
	return s
}

// SanitizeSGR removes all dangerous terminal escape sequences (OSC, DCS, APC,
// PM, SOS, non-SGR CSI, 2-byte ESC, C0/C1 controls, DEL) while preserving
// valid SGR (\x1b[...m) color/style sequences, \n, and \t.
func SanitizeSGR(s string) string {
	if !needsSanitize(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	NewSGRSanitizer(&b).Write([]byte(s))
	return b.String()
}

// needsSanitize is a fast-path check for strings containing no C0 controls
// (other than \n and \t), no DEL, and no UTF-8 C1 lead byte (0xC2).
func needsSanitize(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 0x20 && c != '\n' && c != '\t') || c == 0x7f || c == 0xc2 {
			return true
		}
	}
	return false
}

func (s *Sanitizer) Write(p []byte) (int, error) {
	out := make([]byte, 0, len(p))
	for _, b := range p {
		out = s.step(out, b)
	}
	if len(out) > 0 {
		if _, err := s.w.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (s *Sanitizer) step(out []byte, b byte) []byte {
	switch s.st {
	case sanGround:
		switch {
		case b == 0x1b:
			s.st = sanEsc
		case b == 0xc2:
			s.st = sanC2
		case b == '\n' || b == '\t':
			out = append(out, b)
		case b < 0x20 || b == 0x7f:
			// drop C0 control characters (including \r, BEL, BS, NUL) and DEL
		default:
			out = append(out, b)
		}

	case sanC2:
		switch {
		case b == 0x9b: // C1 CSI (never allowed as SGR)
			s.st = sanCSI
			s.csiBuf = s.csiBuf[:0]
			s.csiOK = false
		case b == 0x9d: // C1 OSC
			s.st = sanOSC
		case b == 0x90 || b == 0x98 || b == 0x9e || b == 0x9f: // C1 DCS/SOS/PM/APC
			s.st = sanStr
		case b >= 0x80 && b <= 0x9f:
			// drop other C1 control characters
			s.st = sanGround
		default:
			// normal printable UTF-8 sequence starting with 0xC2 (e.g. ·, ±, ©)
			out = append(out, 0xc2)
			s.st = sanGround
			return s.step(out, b)
		}

	case sanEsc:
		switch b {
		case '[':
			s.st = sanCSI
			s.csiBuf = s.csiBuf[:0]
			s.csiOK = s.allowSGR
		case ']':
			s.st = sanOSC
		case 'P', 'X', '^', '_': // DCS, SOS, PM, APC
			s.st = sanStr
		default:
			switch {
			case b >= 0x20 && b <= 0x2f: // nF intermediate (e.g. ESC ( 0)
				s.st = sanEscInter
			case b >= 0x30 && b <= 0x7e: // single-byte ESC final (e.g. ESC c, ESC 7)
				s.st = sanGround
			case b == 0x1b:
				s.st = sanEsc
			default:
				s.st = sanGround
			}
		}

	case sanEscInter:
		switch {
		case b >= 0x20 && b <= 0x2f:
			// more intermediate bytes
		case b >= 0x30 && b <= 0x7e:
			s.st = sanGround
		case b == 0x1b:
			s.st = sanEsc
		default:
			s.st = sanGround
		}

	case sanCSI:
		switch {
		case b >= 0x30 && b <= 0x3f: // parameter bytes
			if s.csiOK {
				if (b >= '0' && b <= '9') || b == ';' || b == ':' {
					if len(s.csiBuf) < maxSGRParams {
						s.csiBuf = append(s.csiBuf, b)
					} else {
						s.csiOK = false
					}
				} else {
					s.csiOK = false
				}
			}
		case b >= 0x20 && b <= 0x2f: // intermediate bytes (never valid in SGR)
			s.csiOK = false
		case b >= 0x40 && b <= 0x7e: // final byte
			if s.csiOK && b == 'm' {
				out = append(out, 0x1b, '[')
				out = append(out, s.csiBuf...)
				out = append(out, 'm')
			}
			s.csiBuf = s.csiBuf[:0]
			s.st = sanGround
		case b == 0x1b:
			s.csiBuf = s.csiBuf[:0]
			s.st = sanEsc
		default:
			// abort malformed CSI on control/non-ASCII byte
			s.csiBuf = s.csiBuf[:0]
			s.st = sanGround
			if b == '\n' || b == '\t' {
				out = append(out, b)
			}
		}

	case sanOSC:
		switch b {
		case 0x07: // BEL terminates OSC
			s.st = sanGround
		case 0x1b:
			s.st = sanOSCEsc
		case 0xc2:
			s.st = sanOSCC2
		case '\n': // prevent unterminated OSC from swallowing following lines
			s.st = sanGround
			out = append(out, '\n')
		}

	case sanOSCEsc:
		switch b {
		case '\\': // ST terminates OSC
			s.st = sanGround
		case 0x1b:
			s.st = sanOSCEsc
		case '\n':
			s.st = sanGround
			out = append(out, '\n')
		default:
			s.st = sanOSC
		}

	case sanOSCC2:
		switch b {
		case 0x9c: // C1 ST terminates OSC
			s.st = sanGround
		case 0x07:
			s.st = sanGround
		case 0x1b:
			s.st = sanOSCEsc
		case 0xc2:
			s.st = sanOSCC2
		case '\n':
			s.st = sanGround
			out = append(out, '\n')
		default:
			s.st = sanOSC
		}

	case sanStr:
		switch b {
		case 0x1b:
			s.st = sanStrEsc
		case 0xc2:
			s.st = sanStrC2
		case '\n':
			s.st = sanGround
			out = append(out, '\n')
		}

	case sanStrEsc:
		switch b {
		case '\\': // ST terminates DCS/SOS/PM/APC
			s.st = sanGround
		case 0x1b:
			s.st = sanStrEsc
		default:
			s.st = sanStr
		}

	case sanStrC2:
		switch b {
		case 0x9c: // C1 ST terminates DCS/SOS/PM/APC
			s.st = sanGround
		case 0x1b:
			s.st = sanStrEsc
		case 0xc2:
			s.st = sanStrC2
		default:
			s.st = sanStr
		}
	}
	return out
}
