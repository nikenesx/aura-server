package settings

import "testing"

func TestVMDomain(t *testing.T) {
	suffixes := []string{".vetmanager.ru", ".vetmanager2.ru"}
	for in, want := range map[string]string{
		"medvezo52":                        "medvezo52",
		" MedVezo52 ":                      "medvezo52",
		"medvezo52.vetmanager2.ru":         "medvezo52",
		"https://medvezo52.vetmanager2.ru": "medvezo52",
		"https://medvezo52.vetmanager.ru/#/admission?x=1": "medvezo52",
		"http://medvezo52.vetmanager.ru:443/":             "medvezo52",
	} {
		if got, ok := vmDomain(in, suffixes); !ok || got != want {
			t.Errorf("%q: got %q, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "evil.com", "https://medvezo52.evil.com/", "a_b", "x.vetmanager.ru.evil.com", "https://user@evil.com/medvezo52.vetmanager.ru"} {
		if got, ok := vmDomain(in, suffixes); ok {
			t.Errorf("%q must be refused, got %q", in, got)
		}
	}
}
