# Natural-language query

## Sub-features
- Query that matches a saved card → text + that card's flex
- Query with no match → scripted "找不到符合的名片。"

## How to get to it (user POV)
Type a sentence like 「幫我查一下王大明」.

## Driving it with verify.sh
```bash
$V image card-a
$V text query "幫我查一下王大明"
```
Observable end state: captured kinds `gemini.agent` ×3 (search_namecards → display_namecard → final text), then replies: text `已為您找到名片（fake Gemini 腳本回覆）。` + flex `王大明 的名片`.

## Gotchas
- The agent is scripted by `fakes/main.go` (`agentTurn`): it strips 「幫我查一下/查一下/查詢」 and searches the rest. It proves the tool-calling plumbing, not the LLM's choices. Update/modify tools (`update_namecard_*`) are not scripted.
- Without a saved card first, the query finds nothing.
