#!/bin/sh
# Checks a running deployment against the contract. Usage: scripts/smoke.sh https://your-app.onrender.com
set -u
B=${1:?base URL}
fail=0
check() { if printf '%s' "$2" | grep -q -- "$3"; then echo "ok   $1"; else echo "FAIL $1: $(printf '%s' "$2" | head -c 300)"; fail=1; fi; }
P=$(curl -sS -m 90 "$B/api/eval/providers"); check providers "$P" '"providers"'
KEY=$(curl -sS -m 30 -XPOST "$B/api/eval/team" -d '{"rpm":60,"budget_inr":20}' | sed -n 's/.*"api_key":"\([^"]*\)".*/\1/p')
check team "$KEY" tmt_
chat() { body=$1; shift; curl -sS -m 90 -i "$B/v1/chat/completions" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' "$@" -d "$body"; }
M='"model":"auto","messages":[{"role":"user","content":"Say hello in five words."}]'
check completion "$(chat "{$M}" -H 'X-Tomato-Cache: off')" '"choices"'
check stream "$(chat "{$M,\"stream\":true}" -H 'X-Tomato-Cache: off')" 'data: \[DONE\]'
TOOLS='"tools":[{"type":"function","function":{"name":"get_weather","description":"Weather for a city","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]'
check tools "$(chat "{\"model\":\"auto\",\"messages\":[{\"role\":\"user\",\"content\":\"What is the weather in Pune? Use the tool.\"}],$TOOLS}")" tool_calls
# Force every provider in turn to be the only one left, so each real one is exercised.
NAMES=$(printf '%s' "$P" | sed 's/.*\[\(.*\)\].*/\1/' | tr -d '"' | tr ',' ' ')
for keep in $NAMES; do
  chaos=""; for n in $NAMES; do [ "$n" = "$keep" ] || chaos="$chaos,fail-provider=$n"; done
  r=$(chat "{$M}" -H "X-Tomato-Chaos: ${chaos#,}" -H 'X-Tomato-Cache: off'); check "only $keep" "$r" "x-tomato-provider: $keep"
  r=$(chat "{\"model\":\"auto\",\"messages\":[{\"role\":\"user\",\"content\":\"What is the weather in Pune? Use the tool.\"}],$TOOLS,\"stream\":true}" -H "X-Tomato-Chaos: ${chaos#,}"); check "only $keep, streamed tool call" "$r" tool_calls
done
exit $fail
