# Feature map

Drive everything with `scripts/verify.sh` (see `../SKILL.md`). Start from a fresh `launch`; every feature file assumes empty memory unless it says otherwise.

| Feature | File | Entry |
|---|---|---|
| Upload a card photo | [upload-card.md](upload-card.md) | image event |
| Natural-language query | [text-query.md](text-query.md) | text event → ADK agent |
| Add a memo (interactive state) | [add-memo.md](add-memo.md) | postback + text |
| Remove duplicates (confirm flow) | [remove-duplicates.md](remove-duplicates.md) | text `remove` + postback |
| Quick-reply menu (stats / list / test / help) | [quick-menu.md](quick-menu.md) | postback |

Not mapped yet: edit field confirm (`confirm_update` after an ADK update), add backside, multi-photo imageSet, QR/contact download, email, signature rejection (covered by `scripts/local_test.sh`).
