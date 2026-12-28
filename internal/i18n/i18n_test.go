package i18n

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestDetectLangFollowsTheLocale: LC_ALL decides, then LC_MESSAGES, then LANG.
func TestDetectLangFollowsTheLocale(t *testing.T) {
	for _, tt := range []struct{ all, messages, lang, want string }{
		{"", "", "", "en"},
		{"", "", "pl_PL.UTF-8", "pl"},
		{"", "de_AT.UTF-8", "pl_PL.UTF-8", "de"},
		{"fr", "de_AT.UTF-8", "pl_PL.UTF-8", "fr"},
		{"", "", "zh_CN.UTF-8", "zh-Hans"},
		{"", "", "zh_TW.UTF-8", "zh-Hant"},
		{"", "", "zh_HK", "zh-Hant"},
	} {
		t.Setenv("LC_ALL", tt.all)
		t.Setenv("LC_MESSAGES", tt.messages)
		t.Setenv("LANG", tt.lang)
		if got := DetectLang(); got != tt.want {
			t.Errorf("LC_ALL=%q LC_MESSAGES=%q LANG=%q: %q, want %q", tt.all, tt.messages, tt.lang, got, tt.want)
		}
	}
	t.Setenv("LC_ALL", "C.UTF-8")
	if got := NewTranslator("").T("cpu"); got != "CPU" {
		t.Errorf("without a language, cpu reads %q, want the English CPU", got)
	}
}

func TestTranslator_FallbackToEnglish(t *testing.T) {
	// English translator basic functionality
	translator := NewTranslator("en")
	if translator.T("cpu") != "CPU" {
		t.Errorf("Expected 'CPU', got %s", translator.T("cpu"))
	}

	// Unknown language should fall back to English
	unknownTranslator := NewTranslator("unknown_lang")
	if unknownTranslator.T("cpu") != "CPU" {
		t.Errorf("Expected 'CPU', got %s", unknownTranslator.T("cpu"))
	}

	// Missing key fallback
	if unknownTranslator.T("missing_key_that_does_not_exist") != "missing_key_that_does_not_exist" {
		t.Errorf("Expected raw key for missing translation")
	}
}

func TestCurrentUITranslationsCoverEveryLocale(t *testing.T) {
	englishData, err := locales.ReadFile("locales/en.json")
	if err != nil {
		t.Fatal(err)
	}
	var english map[string]string
	if err := json.Unmarshal(englishData, &english); err != nil {
		t.Fatal(err)
	}

	for _, lang := range SupportedLangs {
		data, readErr := locales.ReadFile(fmt.Sprintf("locales/%s.json", lang))
		if readErr != nil {
			t.Errorf("%s: %v", lang, readErr)
			continue
		}
		var translation map[string]string
		if err := json.Unmarshal(data, &translation); err != nil {
			t.Errorf("%s: %v", lang, err)
			continue
		}
		// Every English string is translated everywhere: a key added to
		// en.json alone would show English in the other languages.
		for key := range english {
			if strings.TrimSpace(translation[key]) == "" {
				t.Errorf("%s: missing %q, which en.json has", lang, key)
			}
		}
		for key := range translation {
			if _, active := english[key]; !active {
				t.Errorf("%s: obsolete key %q, which en.json no longer has", lang, key)
			}
		}
		if lang != "en" && translation["si_back_dashboard"] == english["si_back_dashboard"] {
			t.Errorf("%s: system-info translations still fall back to English", lang)
		}
	}
}
