package sshremote

import "testing"

func TestValidate(t *testing.T) {
	for _, dest := range []string{
		"box", "my-box.example.com", "lucas@box", "a@b@box", "10.0.0.2", "::1", "user@fe80::1%en0",
		"ssh://box", "ssh://user@box:2222", "ssh://[::1]", "ssh://user@[fe80::1]:22", "work_alias",
	} {
		if err := Validate(dest); err != nil {
			t.Errorf("Validate(%q) = %v", dest, err)
		}
	}
	for _, dest := range []string{
		"", " ", "box ", "b ox", "box\n", "box\x00", "-oProxyCommand=x", "-", "user@-oProxyCommand=x", "-u@box",
		"@box", "user@", "a/b", "box;rm", "http://box", "ssh://", "ssh://@box", "ssh://u:p@box", "ssh://box:",
		"box:22", "ssh://box:22:33", "ssh://::1", "ssh://[bad]", "ssh://u%0aname@box", "ssh://box:0", "ssh://box:70000", "ssh://box:x", "ssh://box/path", "ssh://box?q", "ssh://box#f", "ssh://[::1",
	} {
		if err := Validate(dest); err == nil {
			t.Errorf("Validate(%q) accepted it", dest)
		}
	}
}
