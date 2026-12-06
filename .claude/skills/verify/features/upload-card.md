# Upload a card photo

## Sub-features
- Single image → OCR → save → flex card + "名片資料已經成功加入資料庫。"
- Same card again → "這個名片已經存在資料庫中。"

## How to get to it (user POV)
Send a photo of a business card to the bot.

## Driving it with verify.sh
```bash
$V image card-a          # fake OCR returns 王大明 / 測試股份有限公司
$V image card-a-again    # duplicate
```
Observable end state: reply 1 = flex with altText `王大明 的名片` then text `名片資料已經成功加入資料庫。` with quick replies including `📸 補拍背面`; captured kinds include `line.content`, `gemini.vision`. Repeat upload replies `這個名片已經存在資料庫中。`.

## Gotchas
- OCR is fake: this does not test recognition quality. The image is a generated 64x40 PNG.
- Multi-photo (imageSet) and backside flows are not mapped.
