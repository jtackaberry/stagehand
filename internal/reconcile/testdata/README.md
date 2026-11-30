# Golden reconciliation cases

Each file in `golden/` is one case: real episode lists from TheTVDB and TVmaze, trimmed to the
stretch that shows one behaviour, and the verdict a person reviewed. `comment` says what the case
covers and `source` which series it came from and when.

The inputs were captured with `stagehand reconcile <ids> --save-input` and trimmed to a date window.
They hold only what the algorithm reads: provider episode ids, codes, absolute numbers, titles and
air dates. No overviews, images or cast.

## Licensing

**TVmaze** licenses its API data under CC BY-SA, and its episodes here are from
<https://www.tvmaze.com/api> and remain theirs under that licence.

**TheTVDB** grants no redistribution licence, so its episodes are kept to minimal excerpts: a few
weeks of a series, never a catalogue. Keep it that way when adding a case.

## Changing a verdict

`go test ./internal/reconcile -run Golden -update` rewrites every `expect` from the current
implementation. That's only as good as the review that follows it: read the diff, check each changed
line against the input, and say in the commit why the new verdict is right.
