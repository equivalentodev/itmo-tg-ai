package telegram

import (
	"strings"
	"unicode"
	"unicode/utf16"
)

// Форматирование кода в ответах модели.
//
// Модель оформляет код как в Markdown: блоком ```язык ... ``` или `коротко` в строке.
// Мы убираем эти служебные символы из текста и передаём Telegram отдельный список
// entities: «с позиции X длиной Y — блок кода». Так не нужно экранировать текст
// (как в MarkdownV2), а модель не может вставить другую разметку (ссылки, жирный) —
// форматируется только код, и только нашим кодом.

// Entity — фрагмент текста с форматированием. Offset и Length — в UTF-16 единицах,
// как требует Telegram Bot API (эмодзи занимают две единицы).
type Entity struct {
	Type     string // "pre" — блок кода, "code" — код внутри строки
	Offset   int
	Length   int
	Language string // язык блока для подсветки, например "python"; может быть пустым
}

// Part — одно сообщение для отправки: текст без служебных символов и его entities.
type Part struct {
	Text     string
	Entities []Entity
}

// span — фрагмент кода в индексах рун (до перевода в UTF-16).
type span struct {
	kind       string
	start, end int // [start, end) в рунах «чистого» текста
	lang       string
}

// FormatParts превращает ответ модели в сообщения не длиннее limit UTF-16 единиц:
// находит код, убирает ``` и `, делит текст на части и для каждой части считает entities.
// Блок кода, попавший на границу частей, делится на два блока.
func FormatParts(text string, limit int) []Part {
	plain, spans := parseCode(text)
	var parts []Part
	for _, r := range splitRanges(plain, limit) {
		// Telegram обрезает пробелы по краям сообщения — делаем это сами,
		// иначе позиции entities сместились бы относительно текста.
		start, end := trimRange(plain, r[0], r[1])
		if start >= end {
			continue
		}
		part := Part{Text: string(plain[start:end])}
		for _, s := range spans {
			// Пересечение фрагмента кода с этой частью.
			a, b := max(s.start, start), min(s.end, end)
			if a >= b {
				continue
			}
			part.Entities = append(part.Entities, Entity{
				Type:     s.kind,
				Offset:   utf16Len(plain[start:a]),
				Length:   utf16Len(plain[a:b]),
				Language: s.lang,
			})
		}
		parts = append(parts, part)
	}
	return parts
}

// parseCode убирает разметку кода и запоминает, где в оставшемся тексте код.
// Незакрытый блок ``` (например, ответ обрезан по лимиту токенов) считается
// кодом до конца текста.
func parseCode(text string) ([]rune, []span) {
	var (
		out    []rune
		spans  []span
		inside bool   // сейчас внутри блока ```
		start  int    // где начался текущий блок
		lang   string // язык текущего блока
	)
	for _, line := range strings.SplitAfter(text, "\n") {
		fence := strings.HasPrefix(strings.TrimSpace(line), "```")
		switch {
		case fence && !inside:
			// Открывающая строка ```python — в текст не попадает.
			inside, start = true, len(out)
			lang = firstWord(strings.TrimPrefix(strings.TrimSpace(line), "```"))
		case fence && inside:
			// Закрывающая строка ``` — в текст не попадает; блок заканчивается
			// перед последним переводом строки кода.
			end := len(out)
			if end > start && out[end-1] == '\n' {
				end--
			}
			if end > start {
				spans = append(spans, span{kind: "pre", start: start, end: end, lang: lang})
			}
			inside = false
		case inside:
			// Строка кода — как есть, без обработки `.
			out = append(out, []rune(line)...)
		default:
			// Обычный текст: ищем `код` внутри строки.
			out, spans = appendInline(out, spans, line)
		}
	}
	if inside && len(out) > start {
		end := len(out)
		for end > start && unicode.IsSpace(out[end-1]) {
			end--
		}
		if end > start {
			spans = append(spans, span{kind: "pre", start: start, end: end, lang: lang})
		}
	}
	return out, spans
}

// appendInline добавляет строку обычного текста, превращая `x` в entity "code".
// Непарная ` остаётся в тексте как есть.
func appendInline(out []rune, spans []span, line string) ([]rune, []span) {
	runes := []rune(line)
	for i := 0; i < len(runes); i++ {
		if runes[i] != '`' {
			out = append(out, runes[i])
			continue
		}
		// Ищем закрывающую ` в этой же строке.
		j := i + 1
		for j < len(runes) && runes[j] != '`' {
			j++
		}
		if j >= len(runes) || j == i+1 {
			out = append(out, runes[i]) // нет пары или пустые `` — оставляем символ
			continue
		}
		start := len(out)
		out = append(out, runes[i+1:j]...)
		spans = append(spans, span{kind: "code", start: start, end: len(out)})
		i = j
	}
	return out, spans
}

// firstWord — язык из строки ```python3 extra → "python3".
func firstWord(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}

// trimRange сдвигает границы [start, end) внутрь, пропуская пробельные символы.
func trimRange(r []rune, start, end int) (int, int) {
	for start < end && unicode.IsSpace(r[start]) {
		start++
	}
	for end > start && unicode.IsSpace(r[end-1]) {
		end--
	}
	return start, end
}

// utf16Len — длина фрагмента в UTF-16 единицах.
func utf16Len(r []rune) int {
	n := 0
	for _, c := range r {
		n += utf16.RuneLen(c)
	}
	return n
}
