package ldap

import (
	"bytes"
	"testing"
)

func FuzzParseFilter(f *testing.F) {
	f.Add("(uid=alice)")
	f.Add("(&(objectClass=person)(uid=alice>=bob))")
	f.Add("(|(member=cn=a\\2cb,dc=example)(memberUid=alice))")
	f.Add("(!(cn=*admin*))")
	f.Add("(uid=*)")
	f.Add("((((((((((uid=x))))))))))")
	f.Fuzz(func(t *testing.T, input string) {
		pkt, err := ParseFilter(input)
		if err == nil && pkt != nil {
			_ = pkt.Bytes()
		}
	})
}

func FuzzBERDecode(f *testing.F) {
	if pkt, err := ParseFilter("(uid=alice)"); err == nil {
		f.Add(pkt.Bytes())
	}
	f.Add([]byte{0x30, 0x00})
	f.Add([]byte{0x30, 0x84, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{0x04, 0x03, 'a', 'b', 'c'})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ReadPacket(bytes.NewReader(data))
	})
}
