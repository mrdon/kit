"""Summarise a CSV file: row count, and for each column how many cells are
filled and, where they are numbers, the smallest, largest and mean.

Kit writes the file to $KIT_IN/data.csv and the arguments to
$KIT_IN/args.json. The summary is printed, and written as JSON to
$KIT_OUT/result.json.
"""

import csv
import json
import os

IN = os.environ.get("KIT_IN", "../in")
OUT = os.environ.get("KIT_OUT", "../out")


def number(text):
    try:
        return float(text.replace(",", ""))
    except ValueError:
        return None


def main():
    with open(os.path.join(IN, "args.json"), encoding="utf-8") as f:
        args = json.load(f)
    limit = int(args.get("max_columns", 50))

    with open(os.path.join(IN, "data.csv"), encoding="utf-8-sig", newline="") as f:
        rows = list(csv.reader(f))
    header, body = (rows[0], rows[1:]) if rows else ([], [])

    columns = []
    for i, name in enumerate(header[:limit]):
        cells = [r[i].strip() for r in body if i < len(r) and r[i].strip()]
        col = {"name": name, "filled": len(cells)}
        nums = [n for n in map(number, cells) if n is not None]
        if cells and len(nums) == len(cells):
            col.update(min=min(nums), max=max(nums), mean=round(sum(nums) / len(nums), 4))
        columns.append(col)

    result = {"rows": len(body), "columns": columns}
    with open(os.path.join(OUT, "result.json"), "w", encoding="utf-8") as f:
        json.dump(result, f)

    print(f"{len(body)} rows, {len(header)} columns")
    for col in columns:
        line = f"- {col['name']}: {col['filled']} filled"
        if "mean" in col:
            line += f", min {col['min']:g}, max {col['max']:g}, mean {col['mean']:g}"
        print(line)
    if len(header) > limit:
        print(f"({len(header) - limit} more columns not shown)")


main()
