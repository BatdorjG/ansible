#!/usr/bin/env python3
"""
Extract a deterministic seed dataset from Hugging Face.

Source:
    SinclairSchneider/tweets_sample_2026

Output:
    data/seed_tweets.csv

Date range:
    2026-05-01 <= date < 2026-07-01

Sampling:
    Keep the 100,000 rows with the smallest SHA-256
    hashes of their tweet IDs.
"""

import argparse
import csv
import hashlib
import heapq
import os
from datetime import UTC, datetime
from pathlib import Path

from datasets import load_dataset  # type: ignore[import-untyped]

DATASET_ID = "SinclairSchneider/tweets_sample_2026"

START_DATE = datetime(2026, 5, 1, tzinfo=UTC)
END_DATE = datetime(2026, 7, 1, tzinfo=UTC)

COLUMNS = [
    "id",
    "username",
    "name",
    "text",
    "date",
    "likes",
    "retweets",
    "comments",
]


def parse_date(value):
    """Parse source timestamp and normalize it to UTC."""
    if not value:
        return None

    try:
        date = datetime.fromisoformat(str(value).strip())

        if date.tzinfo is None:
            date = date.replace(tzinfo=UTC)

        return date.astimezone(UTC)

    except ValueError, TypeError:
        return None


def safe_count(value):
    """Convert an engagement count to a non-negative integer."""
    try:
        return max(0, int(value or 0))
    except ValueError, TypeError:
        return 0


def normalize_row(row):
    """Map source fields into the target CSV schema."""

    tweet_id = row.get("id")
    username = row.get("username")
    text = row.get("text")
    name = row.get("name")

    if tweet_id is None or username is None or text is None:
        return None

    tweet_id = str(tweet_id)
    username = str(username).strip()
    text = str(text)

    if not tweet_id or not username or not text.strip():
        return None

    date = parse_date(row.get("date"))

    if date is None or not START_DATE <= date < END_DATE:
        return None

    return {
        "id": tweet_id,
        "username": username,
        "name": str(name or "").strip(),
        "text": text,
        "date": date.isoformat(),
        # Source column "quotes" actually contains likes.
        "likes": safe_count(row.get("quotes")),
        "retweets": safe_count(row.get("retweets")),
        "comments": safe_count(row.get("comments")),
    }


def extract(output: Path, limit: int, revision: str):
    print(f"Dataset: {DATASET_ID}")
    print(f"Revision: {revision}")
    print(f"Date range: {START_DATE} -> {END_DATE}")
    print(f"Maximum rows: {limit}")

    dataset = load_dataset(
        DATASET_ID,
        split="train",
        streaming=True,
        revision=revision,
    )

    # Keep only the limit smallest hashes.
    # Heap root represents the largest selected hash.
    heap: list[tuple[int, str]] = []
    selected = {}

    scanned = 0
    matched = 0

    for source_row in dataset:
        scanned += 1

        row = normalize_row(source_row)

        if row is None:
            continue

        matched += 1

        tweet_id = row["id"]

        # Dataset documentation states IDs are unique.
        if tweet_id in selected:
            continue

        digest = int.from_bytes(
            hashlib.sha256(tweet_id.encode("utf-8")).digest(),
            byteorder="big",
        )

        entry = (-digest, tweet_id)

        if len(heap) < limit:
            heapq.heappush(heap, entry)
            selected[tweet_id] = (digest, row)

        elif digest < -heap[0][0]:
            _, removed_id = heapq.heapreplace(heap, entry)

            del selected[removed_id]
            selected[tweet_id] = (digest, row)

        if scanned % 1_000_000 == 0:
            print(
                f"Scanned: {scanned:,} | "
                f"Matched: {matched:,} | "
                f"Selected: {len(selected):,}"
            )

    # Sort by hash to produce deterministic output.
    ordered_rows = sorted(
        selected.values(),
        key=lambda item: (item[0], item[1]["id"]),
    )

    output.parent.mkdir(parents=True, exist_ok=True)

    temporary = output.with_suffix(output.suffix + ".tmp")

    try:
        with temporary.open(
            "w",
            encoding="utf-8",
            newline="",
        ) as file:
            writer = csv.DictWriter(
                file,
                fieldnames=COLUMNS,
                quoting=csv.QUOTE_MINIMAL,
                lineterminator="\n",
            )

            writer.writeheader()

            for _, row in ordered_rows:
                writer.writerow(row)

        os.replace(temporary, output)

    finally:
        if temporary.exists():
            temporary.unlink()

    print("\nExtraction completed.")
    print(f"Scanned: {scanned:,}")
    print(f"Matched: {matched:,}")
    print(f"Exported: {len(ordered_rows):,}")
    print(f"Output: {output}")


def main():
    parser = argparse.ArgumentParser(
        description="Extract reproducible Twitter seed data."
    )

    parser.add_argument(
        "--output",
        type=Path,
        default=Path("data/seed_tweets.csv"),
    )

    parser.add_argument(
        "--limit",
        type=int,
        default=100_000,
    )

    parser.add_argument(
        "--revision",
        default="main",
        help="Hugging Face dataset revision or commit hash.",
    )

    args = parser.parse_args()

    if args.limit <= 0:
        parser.error("--limit must be greater than zero")

    extract(args.output, args.limit, args.revision)


if __name__ == "__main__":
    main()
