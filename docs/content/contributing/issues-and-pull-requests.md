---
title: Issues and Pull Requests
---

## Opening an Issue

For installation and configuration questions, ask in [Discussions](https://github.com/wg-easy/wg-easy/discussions/new?category=q-a). For bugs and feature requests, check the [README](https://github.com/wg-easy/wg-easy#readme), the docs for your version and [existing issues](https://github.com/wg-easy/wg-easy/issues) first.

Choose the appropriate [issue template](https://github.com/wg-easy/wg-easy/issues/new/choose). Reports without a template may be closed. The author or maintainers can close an issue at any time, including when it is resolved, duplicated or outside the scope of wg-easy.

- **Bug report** — Include your wg-easy version, operating system, installation method and any relevant tools. Give the shortest steps that reproduce the problem, what you expected and what happened. Include the exact error and relevant logs in a code block. Remove passwords, private keys, tokens and configuration links.
- **Feature request** — Describe what you're trying to do, how you do it today and what would make it easier. For a larger change, an issue is a good place to discuss the approach before writing code.

Report bugs in a dependency to that project. If wg-easy needs a dependency update to fix a bug, explain how to reproduce it in wg-easy.

## Pull Requests

1. Fork the repository and create a branch from `master`.
2. Keep the change focused. Follow the surrounding code style, update the relevant docs and [run the checks for your change](./general.md).
3. Commit your changes and push the branch to your fork. Optionally [sign your commits](https://docs.github.com/en/authentication/managing-commit-signature-verification/signing-commits).
4. Open a pull request against `master`. Fill out the template, link any related issue and describe how you tested the change. Include screenshots for visual changes.

Please read the [contribution policy](https://github.com/wg-easy/wg-easy/blob/master/contributing.md), including the disclosure requirements. Check the CI results and respond to review questions. Merged changes ship in the next successful `:edge` build.
