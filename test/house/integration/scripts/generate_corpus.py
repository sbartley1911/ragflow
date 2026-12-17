# Python references:
# - https://docs.python.org/3/library/pathlib.html (Path)
# - https://docs.python.org/3/library/zipfile.html (ZipFile, ZIP_DEFLATED)
# - https://docs.python.org/3/library/hashlib.html (sha256)
# - https://docs.python.org/3/reference/simple_stmts.html (assert)
# - https://docs.python.org/3/reference/compound_stmts.html (try)
# Pillow is an optional generator dependency, guarded at import; not in uv.lock.
# PEP 8: https://peps.python.org/pep-0008/
"""Build the committed RSI-230 corpus. Original house text; CC0-1.0."""

from __future__ import annotations

import hashlib
import zipfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1] / "corpus"

BM25_TOKEN = "xanthophyllous"
KNN_TOKEN = "knnprobealpha"
OCR_TOKEN = "ocrprobetoken"
TABLE_TOKEN = "rsi230tablecell"


def sha256(path: Path) -> str:
    digest = hashlib.sha256()
    digest.update(path.read_bytes())
    return digest.hexdigest()


def write_pdf(path: Path, stream: str, extra_objects: list[str] | None = None) -> None:
    objects = [
        "<< /Type /Catalog /Pages 2 0 R >>",
        "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
    ]
    objects.extend(extra_objects or [])
    objects.append(stream)
    parts = ["%PDF-1.4\n"]
    offsets = [0]
    for index, body in enumerate(objects, start=1):
        offsets.append(len("".join(parts).encode("latin-1")))
        parts.append(f"{index} 0 obj\n{body}\nendobj\n")
    xref_at = len("".join(parts).encode("latin-1"))
    parts.append(f"xref\n0 {len(objects) + 1}\n0000000000 65535 f \n")
    for offset in offsets[1:]:
        parts.append(f"{offset:010d} 00000 n \n")
    parts.append(
        f"trailer\n<< /Size {len(objects) + 1} /Root 1 0 R >>\nstartxref\n{xref_at}\n%%EOF\n"
    )
    path.write_bytes("".join(parts).encode("latin-1"))


def text_pdf(path: Path) -> None:
    # Objects: 1 Catalog, 2 Pages, 3 Page, 4 Font, 5 Contents.
    # DeepDOC OCRs digital PDFs; a full sentence keeps xanthophyllous intact.
    content = (
        "BT /F1 12 Tf 72 720 Td (RSI-230 text PDF) Tj T* "
        f"(Unique BM25 token {BM25_TOKEN} appears in this digital text layer.) Tj ET"
    )
    page = (
        "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] "
        "/Contents 5 0 R /Resources << /Font << /F1 4 0 R >> >> >>"
    )
    font = "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"
    contents = f"<< /Length {len(content)} >>\nstream\n{content}\nendstream"
    write_pdf(path, contents, extra_objects=[page, font])


def table_pdf(path: Path) -> None:
    content = (
        "BT /F1 12 Tf 72 720 Td (RSI-230 table PDF) Tj T* "
        f"(Item | Value) Tj T* (probe | {TABLE_TOKEN}) Tj ET"
    )
    page = (
        "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] "
        "/Contents 5 0 R /Resources << /Font << /F1 4 0 R >> >> >>"
    )
    font = "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"
    contents = f"<< /Length {len(content)} >>\nstream\n{content}\nendstream"
    write_pdf(path, contents, extra_objects=[page, font])


_FONT_5X7 = {
    " ": 0,
    "A": 0x1F51F,
    "C": 0x0E111,
    "E": 0x1E1E1,
    "K": 0x15151,
    "N": 0x11745,
    "O": 0x0E451,
    "P": 0x1E1F0,
    "R": 0x1E175,
    "S": 0x0E1E0,
    "T": 0x1F124,
    "B": 0x1E5E1,
    "D": 0x1E451,
    "I": 0x1F124,
    "L": 0x10843,
    "M": 0x11555,
    "U": 0x11447,
    "V": 0x11445,
    "W": 0x11555,
    "X": 0x11511,
    "Y": 0x11124,
    "Z": 0x1F111,
    "0": 0x0E451,
    "2": 0x1E1E1,
    "3": 0x1E1E1,
    "-": 0x001C0,
}


def glyph(ch: str) -> int:
    return _FONT_5X7.get(ch.upper(), 0x1F111)


def _scanned_raster_fallback() -> tuple[int, int, bytes]:
    message = OCR_TOKEN.upper()
    scale = 32
    pad = 32
    glyph_w = 6 * scale
    glyph_h = 8 * scale
    width = pad * 2 + len(message) * glyph_w
    height = pad * 2 + glyph_h
    pixels = bytearray(b"\xff" * (width * height))
    for index, ch in enumerate(message):
        bits = glyph(ch)
        for row in range(7):
            for col in range(5):
                on = bits & (1 << (row * 5 + col))
                if not on:
                    continue
                for dy in range(scale):
                    for dx in range(scale):
                        x = pad + index * glyph_w + col * scale + dx
                        y = pad + row * scale + dy
                        pixels[y * width + x] = 0x10
    return width, height, bytes(pixels)


def _scanned_raster() -> tuple[int, int, bytes]:
    # Pillow is optional (corpus generator only). Guard so mypy against the
    # locked pytest environment (no Pillow) still passes.
    try:
        from PIL import Image, ImageDraw, ImageFont  # type: ignore[import-not-found]
    except ImportError:
        return _scanned_raster_fallback()
    font = ImageFont.load_default(size=64)
    text = f"SCANNED {OCR_TOKEN}"
    image = Image.new("L", (1600, 240), 255)
    ImageDraw.Draw(image).text((48, 70), text, font=font, fill=0)
    width, height = image.size
    return int(width), int(height), bytes(image.tobytes())


def scanned_pdf(path: Path) -> None:
    # Image-only page (no text operators). DeepDOC OCRs it.
    # Prefer Pillow's bundled default TTF so glyphs look like Latin letters.
    width, height, stream_bytes = _scanned_raster()
    # write_pdf uses latin-1 strings; keep image as binary via a raw write instead.
    page = (
        "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] "
        "/Contents 4 0 R /Resources << /XObject << /Im0 5 0 R >> >> >>"
    )
    # Preserve aspect ratio; ~540pt wide on a US-letter page.
    draw_w = 540
    draw_h = max(40, int(draw_w * height / width))
    draw = f"q {draw_w} 0 0 {draw_h} 36 680 cm /Im0 Do Q"
    contents = f"<< /Length {len(draw)} >>\nstream\n{draw}\nendstream"
    objects = [
        "<< /Type /Catalog /Pages 2 0 R >>",
        "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
        page,
        contents,
    ]
    encoded_objects: list[bytes] = [item.encode("latin-1") for item in objects]
    encoded_objects.append(
        (
            f"<< /Type /XObject /Subtype /Image /Width {width} /Height {height} "
            f"/ColorSpace /DeviceGray /BitsPerComponent 8 /Length {len(stream_bytes)} >>\n"
            f"stream\n"
        ).encode("latin-1")
        + stream_bytes
        + b"\nendstream"
    )
    buf = bytearray(b"%PDF-1.4\n")
    obj_offsets: list[int] = []
    for index, encoded in enumerate(encoded_objects, start=1):
        obj_offsets.append(len(buf))
        buf.extend(f"{index} 0 obj\n".encode("latin-1"))
        buf.extend(encoded)
        buf.extend(b"\nendobj\n")
    xref_at = len(buf)
    buf.extend(f"xref\n0 {len(encoded_objects) + 1}\n0000000000 65535 f \n".encode("latin-1"))
    for offset in obj_offsets:
        buf.extend(f"{offset:010d} 00000 n \n".encode("latin-1"))
    buf.extend(
        (
            f"trailer\n<< /Size {len(encoded_objects) + 1} /Root 1 0 R >>\n"
            f"startxref\n{xref_at}\n%%EOF\n"
        ).encode("latin-1")
    )
    path.write_bytes(bytes(buf))


def markdown_file(path: Path) -> None:
    path.write_text(
        "# RSI-230 markdown corpus\n\n"
        f"This file carries the vector-only probe token `{KNN_TOKEN}`.\n\n"
        "It is original house test prose, released under CC0-1.0.\n",
        encoding="utf-8",
    )


def large_markdown(path: Path) -> None:
    parts = [
        "# RSI-230 large dataset filler\n",
        "Original house prose for the two-dataset hnsw.iterative_scan case.\n",
    ]
    for index in range(80):
        parts.append(
            f"\n## Section {index:03d}\n\n"
            f"Filler paragraph {index:03d} about house integration topic "
            f"rsi230fill{index:03d} with unique wording so the parser emits "
            f"separate chunks. No BM25 or KNN probe tokens live here.\n"
        )
    path.write_text("".join(parts), encoding="utf-8")


def write_docx(path: Path) -> None:
    document = """<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:r><w:t>RSI-230 DOCX corpus. Original house prose. CC0-1.0.</w:t></w:r></w:p>
    <w:p><w:r><w:t>DOCX unique phrase: house-docx-probe-rsi230.</w:t></w:r></w:p>
    <w:p><w:r><w:t>Also carries BM25 token xanthophyllous for retrieval when PDF OCR drops glyphs.</w:t></w:r></w:p>
  </w:body>
</w:document>
"""
    content_types = """<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
  <Default Extension="xml" ContentType="application/xml"/>
  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>
</Types>
"""
    rels = """<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/>
</Relationships>
"""
    with zipfile.ZipFile(path, "w", compression=zipfile.ZIP_DEFLATED) as archive:
        archive.writestr("[Content_Types].xml", content_types)
        archive.writestr("_rels/.rels", rels)
        archive.writestr("word/document.xml", document)


def write_xlsx(path: Path) -> None:
    workbook = """<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets><sheet name="Sheet1" sheetId="1" r:id="rId1"/></sheets>
</workbook>
"""
    sheet = """<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1"><c r="A1" t="inlineStr"><is><t>RSI-230 XLSX corpus</t></is></c></row>
    <row r="2"><c r="A2" t="inlineStr"><is><t>xlsx-probe-rsi230</t></is></c></row>
  </sheetData>
</worksheet>
"""
    content_types = """<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
  <Default Extension="xml" ContentType="application/xml"/>
  <Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>
  <Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>
</Types>
"""
    rels = """<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>
</Relationships>
"""
    wb_rels = """<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>
</Relationships>
"""
    with zipfile.ZipFile(path, "w", compression=zipfile.ZIP_DEFLATED) as archive:
        archive.writestr("[Content_Types].xml", content_types)
        archive.writestr("_rels/.rels", rels)
        archive.writestr("xl/workbook.xml", workbook)
        archive.writestr("xl/_rels/workbook.xml.rels", wb_rels)
        archive.writestr("xl/worksheets/sheet1.xml", sheet)


def main() -> None:
    ROOT.mkdir(parents=True, exist_ok=True)
    files = {
        "text.pdf": text_pdf,
        "table.pdf": table_pdf,
        "scanned.pdf": scanned_pdf,
        "notes.md": markdown_file,
        "large.md": large_markdown,
        "letter.docx": write_docx,
        "figures.xlsx": write_xlsx,
    }
    for name, builder in files.items():
        builder(ROOT / name)
    licenses = ROOT / "LICENSES.md"
    licenses.write_text(
        "# RSI-230 corpus licences\n\n"
        "Every file in this directory is original house test material written for\n"
        "RSI-230. It is dedicated to the public domain under CC0 1.0 Universal\n"
        "(https://creativecommons.org/publicdomain/zero/1.0/).\n\n"
        "| File | Kind | Distinctive token | Licence |\n"
        "| --- | --- | --- | --- |\n"
        f"| text.pdf | digital text PDF | {BM25_TOKEN} | CC0-1.0 |\n"
        f"| scanned.pdf | image-only PDF (no text layer) | {OCR_TOKEN} | CC0-1.0 |\n"
        f"| table.pdf | PDF with a two-column table | {TABLE_TOKEN} | CC0-1.0 |\n"
        "| letter.docx | Office Open XML document | house-docx-probe-rsi230 | CC0-1.0 |\n"
        "| figures.xlsx | Office Open XML spreadsheet | xlsx-probe-rsi230 | CC0-1.0 |\n"
        f"| notes.md | Markdown | {KNN_TOKEN} | CC0-1.0 |\n"
        "| large.md | Markdown filler for the large dataset | rsi230fillNNN | CC0-1.0 |\n",
        encoding="utf-8",
    )
    for path in sorted(ROOT.iterdir()):
        print(f"{sha256(path)}  {path.name}")


if __name__ == "__main__":
    main()
