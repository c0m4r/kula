package i18n

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestDetectLang(t *testing.T) {
	lang := DetectLang()
	if lang == "" {
		t.Errorf("DetectLang() returned empty string")
	}
}

// TestDetectLangFollowsTheLocale: LC_ALL decides, then LC_MESSAGES, then LANG.
func TestDetectLangFollowsTheLocale(t *testing.T) {
	for _, tt := range []struct{ all, messages, lang, want string }{
		{"", "", "", "en"},
		{"", "", "pl_PL.UTF-8", "pl"},
		{"", "de_AT.UTF-8", "pl_PL.UTF-8", "de"},
		{"fr", "de_AT.UTF-8", "pl_PL.UTF-8", "fr"},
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

func TestHistoricalNavigationTranslations(t *testing.T) {
	translator := NewTranslator("en")
	for key, want := range map[string]string{
		"historical_navigation":   "Historical navigation",
		"live":                    "Live",
		"history_back":            "Back",
		"history_forward":         "Forward",
		"zoom_out":                "Zoom out",
		"pinned_time":             "Pinned time",
		"pinned_time_cleared":     "Pinned time cleared",
		"tier":                    "Tier",
		"time_zone":               "Display time zone",
		"time_zone_local":         "Local",
		"time_zone_utc":           "UTC",
		"use_local_time":          "Use local time",
		"use_utc_time":            "Use UTC",
		"bucket_start":            "Bucket start",
		"bucket_end":              "Bucket end",
		"source":                  "Source",
		"output_resolution":       "Output resolution",
		"contributors":            "Contributors",
		"coverage":                "Coverage",
		"more_series":             "more series",
		"interactive_time_series": "Interactive time-series chart",
		"no_chart_data":           "No chart data in the selected range",
		"chart_keyboard_help":     "Press Enter to pin the nearest point; while pinned, use Left and Right to move, Home and End to jump, and Escape to clear. When unpinned, arrows pan and plus or minus zoom",
		"history_loading":         "Loading historical data",
		"history_failed":          "Historical data could not be loaded",
		"history_empty":           "No historical data in this range",
		"history_partial":         "Historical data loaded with partial coverage",
		"history_complete":        "Historical data loaded",
		"data_table":              "Data",
		"view_chart_data":         "View chart data table",
		"download_csv":            "Download CSV",
		"download_chart_csv":      "Download complete chart data as CSV",
		"chart_data_table":        "Chart data table",
		"select_series":           "Select displayed series",
		"timestamp":               "Timestamp",
		"showing_latest":          "Showing latest",
		"download_csv_all_data":   "Download CSV includes all timestamps",
		"chart_canvas_fallback":   "This chart has an accessible summary and keyboard controls; enable chart data controls in Customization for a table",
	} {
		if got := translator.T(key); got != want {
			t.Errorf("T(%q) = %q, want %q", key, got, want)
		}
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

	required := []string{
		"history_legacy_extrema", "history_extrema_unavailable", "extrema_source",
		"si_back_dashboard", "si_page_title", "si_sections", "si_refresh_now", "si_overview",
		"si_storage", "si_network", "si_devices", "si_sensors", "si_loading", "si_updated",
		"si_refresh_failed", "si_load_failed", "si_unavailable", "si_unnamed_system", "uptime",
		"charts", "show_chart_data_controls", "show_chart_tooltip_details", "show_all_series_envelopes",
		"time_zone", "time_zone_local", "time_zone_utc", "use_local_time", "use_utc_time",
		"quick_ranges", "today", "yesterday", "from", "to", "selected_duration", "cancel",
		"apply_range", "calendar_month", "previous_month", "next_month", "pick_start_day", "pick_end_day",
		"range_time_invalid", "show_calendar", "hour", "minute", "second", "start_of_day", "end_of_day", "now",
		"synced", "not_synced", "source", "users", "self", "rss", "save_chart_image",
		"select_graphs", "hide_gauges", "done", "tv_mode", "tv_mode_hint", "exit_tv_mode", "full_screen",
		"join_charts", "expand_chart", "collapse_chart", "graph_bounds", "y_axis_limit", "y_axis_auto", "y_axis_max",
		"apply", "ai_analyse_graph", "cores", "connected", "disconnected", "pause_resume", "text_smaller",
		"text_bigger", "history_loading",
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
		for _, key := range required {
			if strings.TrimSpace(translation[key]) == "" {
				t.Errorf("%s: missing %q", lang, key)
			}
		}
		// Every English string is translated everywhere: a key added to
		// en.json alone would show English in the other 25 languages.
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
