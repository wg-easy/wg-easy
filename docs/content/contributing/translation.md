---
title: Translation
---

## Update a translation

Edit the matching JSON file in `src/i18n/locales/`. Use `en.json` as the reference for message keys. Translate the values and keep placeholders such as `{name}` intact.

## Add a language

1. Copy `src/i18n/locales/en.json` to a new file named for the locale, such as `fr.json` for French.
2. Translate the messages.
3. Add an entry to `i18n.locales` in `src/nuxt.config.ts`. Use the filename without `.json` as the code, a BCP 47 language tag and the language's own name.

```ts
{
    code: 'fr',
    file: 'fr.json',
    language: 'fr-FR',
    name: 'Français',
}
```

## Check your changes

With `jq` installed, run `pnpm scripts:i18n` from the repository root to compare message keys with English. The percentage counts matching keys, including untranslated text.

[Run the app](./general.md#run-the-app), select your language and check the wording and layout on the pages you changed. Then [open a pull request](./issues-and-pull-requests.md#pull-requests).
