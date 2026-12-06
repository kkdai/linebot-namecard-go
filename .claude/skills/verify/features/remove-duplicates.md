# Remove duplicates (confirmation flow)

## Sub-features
- `remove` with no duplicates → "目前沒有重複的名片資料。"
- `remove` with duplicates → confirm quick reply → `confirm_remove` deletes them

## How to get to it (user POV)
Type `remove`; tap ✅ 確認刪除.

## Driving it with verify.sh
Duplicates cannot be uploaded (upload detects them), so make one:
```bash
$V image card-a
$V image card-b b
B=$($V card-id 李小華)
$V postback edit-email "action=edit_field&card_id=$B&field=email"   # 請輸入「李小華」的新「Email」：
$V text set-email "daming.wang@example.test"                        # 資料已成功更新！ (now duplicates card a)
$V text remove-ask remove          # 偵測到 1 筆重複名片，是否確定要刪除？ quickReply=[✅ 確認刪除, ❌ 取消]
$V postback remove-confirm "action=confirm_remove"   # 已清除 1 筆重複名片資料。
$V text remove-again remove        # 目前沒有重複的名片資料。
```
Observable end state: the three replies above in order; the last proves the duplicate is really gone.

## Gotchas
- `cancel_remove` and expired-state (`操作已過期，請重新操作`) are not walked.
- Deletion targets in-memory data only; Firestore deletion is not verified here.
