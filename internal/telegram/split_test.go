package telegram

import (
	"reflect"
	"strings"
	"testing"
)

func TestSplitShortTextIsOnePart(t *testing.T) {
	if got := Split("привет", 4096); !reflect.DeepEqual(got, []string{"привет"}) {
		t.Errorf("got %q", got)
	}
}

func TestSplitPrefersLineBreaks(t *testing.T) {
	got := Split("aaaa\nbbbb\ncccc", 10)

	if want := []string{"aaaa\nbbbb\n", "cccc"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSplitWithoutSeparatorsCutsByLimit(t *testing.T) {
	text := strings.Repeat("ж", 25)

	got := Split(text, 10)

	if len(got) != 3 || strings.Join(got, "") != text || len([]rune(got[0])) != 10 {
		t.Errorf("got %q", got)
	}
}

func TestSplitCountsEmojiAsTwoUnits(t *testing.T) {
	// 🙂 занимает две UTF-16 единицы: в лимит 5 помещаются только два.
	got := Split("🙂🙂🙂", 5)

	if want := []string{"🙂🙂", "🙂"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSplitEmptyTextGivesNoParts(t *testing.T) {
	if got := Split("   ", 10); len(got) != 0 {
		t.Errorf("got %q", got)
	}
}
