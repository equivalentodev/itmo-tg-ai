#!/usr/bin/env bash
# Первоначальная настройка: создаёт .env из .env.example, генерирует пароль БД
# и спрашивает недостающие секреты скрытым вводом. Повторный запуск безопасен.
set -euo pipefail
cd "$(dirname "$0")/.."

env_file=.env
if [[ ! -f $env_file ]]; then
    cp .env.example "$env_file"
    echo "Создан $env_file из .env.example."
fi
chmod 600 "$env_file"
# Без завершающего перевода строки дописанный параметр склеится с последней строкой.
if [[ -s $env_file && $(tail -c1 "$env_file") != "" ]]; then
    echo >> "$env_file"
fi

# Значение ключа из файла без кавычек.
get() {
    sed -n "s/^$1=//p" "$env_file" | tail -n1 | sed -e "s/^'\(.*\)'$/\1/" -e 's/^"\(.*\)"$/\1/'
}

# Записывает KEY='value'. Значение передаётся через окружение, а не в тексте команды.
set_value() {
    local key=$1 value=$2
    if [[ $value == *"'"* ]]; then
        echo "$key: значение не должно содержать одинарную кавычку." >&2
        exit 1
    fi
    if grep -q "^$key=" "$env_file"; then
        KEY=$key VALUE=$value awk 'BEGIN { k = ENVIRON["KEY"]; v = ENVIRON["VALUE"] }
            index($0, k "=") == 1 { print k "='\''" v "'\''"; next } { print }' \
            "$env_file" > "$env_file.tmp"
        mv "$env_file.tmp" "$env_file"
        chmod 600 "$env_file"
    else
        printf "%s='%s'\n" "$key" "$value" >> "$env_file"
    fi
}

# Ключи, появившиеся в .env.example позже, дописываются со значением из примера.
while IFS= read -r line; do
    key=${line%%=*}
    if ! grep -q "^$key=" "$env_file"; then
        echo "$line" >> "$env_file"
        echo "Добавлен параметр $key."
    fi
done < <(grep -E '^[A-Z_]+=' .env.example)

ask_secret() {
    local key=$1 prompt=$2 value
    if [[ -z $(get "$key") ]]; then
        read -r -s -p "$prompt (ввод скрыт): " value
        echo
        set_value "$key" "$value"
    fi
}

if [[ -z $(get POSTGRES_PASSWORD) ]]; then
    set_value POSTGRES_PASSWORD "$(openssl rand -base64 24 | tr -d '/+=\n')"
    echo "Сгенерирован пароль PostgreSQL."
fi
ask_secret BOT_TOKEN "Токен бота из BotFather"
ask_secret LLM_API_KEY "Ключ LLM API"

for key in LLM_BASE_URL LLM_MODEL; do
    case $(get "$key") in
        "" | *example*) echo "Не забудьте указать $key в $env_file." ;;
    esac
done
echo "Готово. Секреты хранятся только в $env_file (он исключён из Git)."
