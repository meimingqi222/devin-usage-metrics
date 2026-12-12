# Agent Note: A Trae credits account is shown as a balance with its packs, not as windows

Status: implemented

## Problem

Trae CN bills in credits: the usage response lists entitlement packs, each with a credit limit and what was spent of it, and a check-in account gets a pack a day that ends a day later. The quota card drew one bar per pool, "Bonus credits 17%", wrote the end of the earliest pack as "resets in 5h 15m", and filed the balance in the extra line as an overage balance. Nothing said how many credits were left or what the bar was a share of, and an expiring pack read as a quota that would come back. International Trae, billed in credits since 3.6, was still read with the request and dollar figures.

## Decision

- `quota.Result.Credits` carries a credit balance: what is left across every pack, whether that is known or unlimited, and on CN the packs pooled by kind as the official dashboard and cockpit-tools pool them, the plan's own credits apart from what is handed out beside them. Each pack with credit fields is an item with its name, what was spent of it and when it ends.
- The totals follow cockpit-tools (`getTraeCreditsUsage` and `getTraeCreditCategoryGroups` in `src/types/trae.ts`): every pack counts, hidden, spent or inactive; a pack's remaining never goes below zero; a cap of -1 is unlimited; a cap of zero is no cap, and what was spent of it is not added.
- A response that says `is_credits_billing` is a credits account on either platform, and CN is read that way too when its packs carry credit fields. Credits replace the request and dollar figures altogether.
- A credit bar carries no reset time. Credits do not reset: a pack ends and the next one is another pack. The time belongs to the pack, and the card lists it there.
- The card (`creditsBody` in `internal/desktop/quota.go`) follows cockpit-tools' credits summary: the credits left on top, then each pool with "used / total" over a bar, and its packs on a click.
- The balance no longer goes into `Extra`. `ExtraBalance` means overage credit and its label says so; two figures with different meanings must not share a label.

## Alternatives considered

- Keeping the pools as plain windows and adding amounts to them. A window is a quota that resets, and none of this is one.
- Listing the packs in the tray too. Thirty-odd check-in packs have no place there; the tray keeps the pools as bars.

## Consequences

A cached result from before this change carries no `Credits` and still renders as windows. An international credits account has a single "Credits" bar that renews with the plan period and no pools. The pools are named in the UI language, "会员积分" and "奖励积分" in Chinese.

## Verification

- `internal/quota/tencent_trae_test.go::TestParseTraeQuotaUsesCNCreditsModel`
- `internal/quota/tencent_trae_test.go::TestTraeCreditsMatchCockpitTools`
- `internal/quota/tencent_trae_test.go::TestParseTraeQuotaReadsACNAccountsHandedOutCredits`
- `internal/quota/tencent_trae_test.go::TestParseTraeQuotaInternationalCreditsBilling`
- `internal/quota/tencent_trae_test.go::TestFormatCreditsGroupsThousands`
- `internal/desktop/quota_credits_test.go::TestTraeCreditsCardFollowsCockpitTools`
- `internal/desktop/quota_credits_test.go::TestTraeCreditsCardNamesWhatItCannotCount`

Proved, each on a copy of the tree: with hidden and inactive packs left out of the totals, `TestTraeCreditsMatchCockpitTools` and `TestParseTraeQuotaReadsACNAccountsHandedOutCredits` fail; with a pack allowed below zero remaining, the `balance` case fails; with a reset time back on the credit bars, `TestParseTraeQuotaUsesCNCreditsModel` fails; with credits billing read for CN only, `TestParseTraeQuotaInternationalCreditsBilling` fails; with the card back to plain bars, both card tests fail; with a pool's Chinese name dropped, `TestTraeCreditsCardFollowsCockpitTools` fails.
