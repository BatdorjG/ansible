#!/usr/bin/env python3
"""
Fast deterministic seed extraction using DuckDB.
Supports local Parquet shards (--local-dir) or remote hf:// paths.
"""

import argparse
import os
from pathlib import Path

import duckdb

DATASET_ID = "SinclairSchneider/tweets_sample_2026"
START_DATE = "2026-05-01"
END_DATE = "2026-07-01"


def extract(output: Path, limit: int, revision: str, local_dir: Path | None) -> None:
    if local_dir is not None:
        parquet_glob = (local_dir / "*.parquet").as_posix()
    else:
        parquet_glob = f"hf://datasets/{DATASET_ID}@{revision}/data/*.parquet"

    oversample_limit = max(limit + 5_000, int(limit * 1.05))

    output.parent.mkdir(parents=True, exist_ok=True)
    temporary = output.with_suffix(output.suffix + ".tmp")

    con = duckdb.connect()
    con.execute("SET TimeZone = 'UTC';")
    con.execute("SET enable_progress_bar = true;")
    con.execute("SET progress_bar_time = 0;")

    if local_dir is None:
        con.execute("""
            CREATE SECRET IF NOT EXISTS hf_token (
                TYPE huggingface,
                PROVIDER credential_chain
            );
        """)

    print(f"Extracting {limit:,} rows from {parquet_glob} ...")

    copy_query = f"""
        COPY (
            WITH top_candidates AS (
                SELECT
                    CAST(id AS VARCHAR) AS id,
                    trim(CAST(username AS VARCHAR)) AS username,
                    trim(coalesce(CAST(name AS VARCHAR), '')) AS name,
                    CAST(text AS VARCHAR) AS text,
                    strftime(
                        try_cast(date AS TIMESTAMPTZ),
                        '%Y-%m-%dT%H:%M:%S+00:00'
                    ) AS date,
                    greatest(0, coalesce(try_cast(quotes AS BIGINT), 0)) AS likes,
                    greatest(0, coalesce(try_cast(retweets AS BIGINT), 0)) AS retweets,
                    greatest(0, coalesce(try_cast(comments AS BIGINT), 0)) AS comments,
                    sha256(CAST(id AS VARCHAR)) AS id_hash
                FROM read_parquet('{parquet_glob}')
                WHERE id IS NOT NULL
                  AND CAST(id AS VARCHAR) <> ''
                  AND username IS NOT NULL
                  AND trim(CAST(username AS VARCHAR)) <> ''
                  AND text IS NOT NULL
                  AND trim(CAST(text AS VARCHAR)) <> ''
                  AND date >= '{START_DATE}'
                  AND date <  '{END_DATE}'
                ORDER BY id_hash ASC, id ASC
                LIMIT {int(oversample_limit)}
            ),
            deduped AS (
                SELECT *
                FROM top_candidates
                QUALIFY row_number() OVER (PARTITION BY id ORDER BY date ASC) = 1
            )
            SELECT
                id,
                username,
                name,
                text,
                date,
                likes,
                retweets,
                comments
            FROM deduped
            ORDER BY id_hash ASC, id ASC
            LIMIT {int(limit)}
        ) TO '{temporary.as_posix()}' (FORMAT CSV, HEADER true, DELIMITER ',');
    """

    try:
        con.execute(copy_query)
        os.replace(temporary, output)
    finally:
        if temporary.exists():
            temporary.unlink()

    exported = con.execute(
        f"SELECT count(*) FROM read_csv('{output.as_posix()}', header=true)"
    ).fetchall()[0][0]
    print(f"\nExported {exported:,} rows to {output}")


def main() -> None:
    parser = argparse.ArgumentParser(
        description="Extract reproducible Twitter seed data via DuckDB."
    )
    parser.add_argument("--output", type=Path, default=Path("data/seed_tweets.csv"))
    parser.add_argument("--limit", type=int, default=100_000)
    parser.add_argument("--revision", default="main")
    parser.add_argument(
        "--local-dir",
        type=Path,
        default=None,
        help="Directory containing local .parquet shards (skips Hugging Face download).",
    )
    args = parser.parse_args()

    if args.limit <= 0:
        parser.error("--limit must be greater than zero")

    extract(args.output, args.limit, args.revision, args.local_dir)


if __name__ == "__main__":
    main()
