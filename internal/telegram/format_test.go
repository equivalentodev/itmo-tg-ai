package telegram

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestFormatParts(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []Part
	}{
		{
			name: "текст без кода",
			in:   "Просто ответ.",
			want: []Part{{Text: "Просто ответ."}},
		},
		{
			name: "блок кода с языком",
			in:   "Пример:\n```python\ndef f():\n    return 1\n```\nГотово.",
			want: []Part{{
				Text:     "Пример:\ndef f():\n    return 1\nГотово.",
				Entities: []Entity{{Type: "pre", Offset: 8, Length: 21, Language: "python"}},
			}},
		},
		{
			name: "блок без языка",
			in:   "```\nx = 1\n```",
			want: []Part{{Text: "x = 1", Entities: []Entity{{Type: "pre", Offset: 0, Length: 5}}}},
		},
		{
			name: "код в строке",
			in:   "Вызовите `len(xs)` и `sum(xs)`.",
			want: []Part{{
				Text:     "Вызовите len(xs) и sum(xs).",
				Entities: []Entity{{Type: "code", Offset: 9, Length: 7}, {Type: "code", Offset: 19, Length: 7}},
			}},
		},
		{
			name: "непарная обратная кавычка остаётся",
			in:   "Символ ` в тексте",
			want: []Part{{Text: "Символ ` в тексте"}},
		},
		{
			name: "незакрытый блок — код до конца (ответ обрезан)",
			in:   "Код:\n```go\nfmt.Println(1)\n",
			want: []Part{{Text: "Код:\nfmt.Println(1)", Entities: []Entity{{Type: "pre", Offset: 5, Length: 14, Language: "go"}}}},
		},
		{
			name: "обратные кавычки внутри блока не трогаются",
			in:   "```sh\necho `date`\n```",
			want: []Part{{Text: "echo `date`", Entities: []Entity{{Type: "pre", Offset: 0, Length: 11, Language: "sh"}}}},
		},
		{
			// Telegram считает позицию в UTF-16: эмодзи — 2 единицы.
			name: "смещение после эмодзи",
			in:   "🙂 `x`",
			want: []Part{{Text: "🙂 x", Entities: []Entity{{Type: "code", Offset: 3, Length: 1}}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FormatParts(tt.in, MaxMessageLen)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

// Блок кода длиннее лимита делится между сообщениями, и в каждом части
// entity указывает ровно на код внутри этой части.
func TestFormatPartsSplitsCodeBlockAcrossMessages(t *testing.T) {
	// Arrange: 30 строк кода по 9 символов, лимит 100 — выйдет несколько сообщений.
	var code strings.Builder
	for i := 0; i < 30; i++ {
		code.WriteString("x = 1234\n")
	}
	in := "Начало\n```python\n" + code.String() + "```\nКонец"

	// Act
	parts := FormatParts(in, 100)

	// Assert
	if len(parts) < 3 {
		t.Fatalf("частей: %d", len(parts))
	}
	for i, p := range parts {
		units := utf16.Encode([]rune(p.Text))
		if len(units) > 100 {
			t.Errorf("часть %d длиннее лимита: %d", i, len(units))
		}
		for _, e := range p.Entities {
			if e.Offset < 0 || e.Length <= 0 || e.Offset+e.Length > len(units) {
				t.Fatalf("часть %d: entity за пределами текста: %+v", i, e)
			}
			// Внутри entity — только строки кода.
			inside := string(utf16.Decode(units[e.Offset : e.Offset+e.Length]))
			if strings.Contains(inside, "Начало") || strings.Contains(inside, "Конец") {
				t.Errorf("часть %d: в блок кода попал обычный текст: %q", i, inside)
			}
		}
	}
	// Все 30 строк кода дошли до пользователя.
	var all strings.Builder
	for _, p := range parts {
		all.WriteString(p.Text)
		all.WriteByte('\n')
	}
	if got := strings.Count(all.String(), "x = 1234"); got != 30 {
		t.Errorf("строк кода: %d, want 30", got)
	}
}
