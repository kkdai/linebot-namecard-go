# Add a memo (interactive state)

## Sub-features
- Tap 備忘錄 on a card → bot prompts → next text is saved as the memo

## How to get to it (user POV)
On a card, tap the memo button; type the memo.

## Driving it with verify.sh
```bash
$V image card-a
A=$($V card-id 王大明)
$V postback memo-prompt "action=add_memo&card_id=$A"   # 請輸入關於「王大明」的備忘錄：
$V text memo-save "下週三回電"                          # 備忘錄已成功更新！
```
Observable end state: prompt text names the card; the following plain text is consumed as the memo (reply `備忘錄已成功更新！`) instead of going to the query agent (no `gemini.agent` capture in that step).

## Gotchas
- The memo content is not echoed back anywhere visible; confirm it via a query that matches the memo text if needed (note the fake agent only searches by the stripped query text).
- State expires after 600 s; the sweeper is not exercised.
