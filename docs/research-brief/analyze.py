"""Generate the research brief's Markdown analysis from its paired fixture."""

import csv
from decimal import Decimal
from pathlib import Path


def main():
    dataset = Path(__file__).with_name("observations.csv")
    with dataset.open(encoding="utf-8", newline="") as source:
        rows = sorted(csv.DictReader(source), key=lambda row: row["run_id"])

    deltas = []
    print("| Run | Baseline (min) | Candidate (min) | Savings (min) |")
    print("| --- | ---: | ---: | ---: |")
    for row in rows:
        run_id = row["run_id"]
        baseline = int(row["baseline_minutes"])
        candidate = int(row["candidate_minutes"])
        savings = baseline - candidate
        deltas.append(savings)
        print(f"| {run_id} | {baseline} | {candidate} | {savings} |")

    print("\nSavings by run (one # per minute)\n")
    print("```text")
    for row, savings in zip(rows, deltas):
        print(f'{row["run_id"]}  {"#" * savings}')
    print("```\n")

    count = len(deltas)
    mean = Decimal(sum(deltas)) / count
    variance = sum((savings - mean) ** 2 for savings in deltas) / (count - 1)
    print(f"- Sample size: {count} pairs")
    print(f"- Mean savings: {mean} minutes")
    print(f"- Observed range: {min(deltas)} to {max(deltas)} minutes")
    print(f"- Sample standard deviation: {variance.sqrt():.2f} minutes")


if __name__ == "__main__":
    main()
