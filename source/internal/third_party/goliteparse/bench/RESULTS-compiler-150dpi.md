# goliteparse OCR benchmark

wazero compiler, darwin/arm64, 8 CPUs, DPI 150, module compile 7513 ms, peak RSS 928 MB

| Case | Pages | ms/page (warm) | first call ms | OCR fields exact | text-layer fields exact | OCR CER vs text layer | mean conf |
|---|---|---|---|---|---|---|---|
| northline-clean | 2 | 8417 | 16887 | 10/10 | 10/10 | 13.4% | 0.99 |
| northline-text-layer-conflict | 2 | 8561 | 17011 | 10/10 | 10/10 | n/a | 0.99 |
| northline-bad-arithmetic | 2 | 8499 | 17976 | 10/10 | 10/10 | 13.4% | 0.99 |
| northline-photo-page1 | 1 | 9418 | 11474 | 6/6 | n/a | n/a | 0.99 |
| northline-photo-page2 | 1 | 7895 | 7988 | 7/7 | n/a | n/a | 0.99 |

- northline-clean: OCR reads amount due as "350.50"
- northline-text-layer-conflict: OCR reads amount due as "350.50"
- northline-bad-arithmetic: OCR reads amount due as "355.00"
- northline-photo-page2: OCR reads amount due as "350.50"
