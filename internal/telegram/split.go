package telegram

import (
	"strings"
	"unicode"
	"unicode/utf16"
)

// MaxMessageLen — лимит обычного сообщения Telegram. Telegram считает длину
// в UTF-16 единицах, поэтому эмодзи и некоторые символы занимают по две.
const MaxMessageLen = 4096

// Split делит текст на части не длиннее limit UTF-16 единиц. Разрез ставится
// после последнего перевода строки или пробела в пределах лимита, а если их
// нет — по границе символа. Склейка частей даёт исходный текст; части только
// из пробельных символов отбрасываются, потому что Telegram их не отправит.
func Split(text string, limit int) []string {
	var parts []string
	// Работаем с рунами (символами), а не байтами — чтобы не разрезать букву пополам.
	runes := []rune(text)
	for len(runes) > 0 {
		// Сколько символов максимум влезает в лимит.
		cut := fitPrefix(runes, limit)
		// Если остаток не влез целиком — стараемся резать красиво:
		// сначала по переводу строки, иначе по пробелу, иначе как есть.
		if cut < len(runes) {
			if i := lastBreak(runes[:cut], '\n'); i > 0 {
				cut = i
			} else if i := lastBreak(runes[:cut], ' '); i > 0 {
				cut = i
			}
		}
		if part := string(runes[:cut]); strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
		runes = runes[cut:] // переходим к остатку
	}
	return parts
}

// fitPrefix возвращает число рун, которое помещается в limit UTF-16 единиц.
func fitPrefix(runes []rune, limit int) int {
	units := 0
	for i, r := range runes {
		units += utf16.RuneLen(r) // 1 для обычных символов, 2 для эмодзи
		if units > limit {
			return i
		}
	}
	return len(runes)
}

// lastBreak возвращает позицию сразу после последнего разделителя sep
// во второй половине среза: так части не становятся слишком короткими.
// -1 — подходящего разделителя нет.
func lastBreak(runes []rune, sep rune) int {
	for i := len(runes) - 1; i >= len(runes)/2; i-- {
		// Для пробела подходит любой пробельный символ (табуляция и т. п.).
		if runes[i] == sep || (sep == ' ' && unicode.IsSpace(runes[i])) {
			return i + 1 // разделитель остаётся в конце текущей части
		}
	}
	return -1
}
