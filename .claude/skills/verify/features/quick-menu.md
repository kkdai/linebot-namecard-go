# Quick-reply menu (stats / list / test / help)

## Sub-features
- 📊 統計 `action=show_stats`, 📋 列表 `action=show_list`, 🧪 測試 `action=show_test` (sample flex), ℹ️ 說明 `action=show_help`

## How to get to it (user POV)
Tap the quick-reply buttons under any bot message.

## Driving it with verify.sh
```bash
$V postback help "action=show_help"
$V postback stats "action=show_stats"
```
Observable end state: help text starts `ℹ️ 名片管理機器人使用說明`; stats reads `總名片數：N 張` and tracks uploads/removals.

## Gotchas
- Needs no Gemini or saved data; the cheapest smoke test of the whole signed-webhook → reply path.
