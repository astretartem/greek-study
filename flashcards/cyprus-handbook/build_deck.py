#!/usr/bin/env python3
"""Собирает Anki-колоду из cards.txt.

    python3 build_deck.py            # пишет cyprus-handbook-anki.csv рядом со скриптом

Колонки CSV: Greek, Transliteration, Meaning, Example, ExampleTranslation, Chapter, Topic, Deck, Tags.
Строки-заголовки (#separator, #deck column, #tags column) Anki понимает при импорте сам.
"""
import csv
import re
import sys
import unicodedata
from pathlib import Path

HERE = Path(__file__).resolve().parent
SRC = HERE / "cards.txt"
OUT = HERE / "cyprus-handbook-anki.csv"
DECK_ROOT = "Кипр · справочник"

# ---------- транслитерация ----------
# Фонетическая латиница: ударение — акут над гласной (ó), δ→dh, θ→th, χ→h, γ→gh / y (перед е, и).

ACUTE = "́"
DIAER = "̈"
VOWELS = set("αεηιουω")
FRONT = ("ε", "η", "ι", "υ", "ει", "οι", "αι")  # звуки [e]/[i]
VOICELESS = set("θκξπστφχψ")
SIMPLE = {
    "β": "v", "δ": "dh", "ζ": "z", "θ": "th", "κ": "k", "λ": "l", "μ": "m", "ν": "n",
    "ξ": "ks", "π": "p", "ρ": "r", "σ": "s", "ς": "s", "τ": "t", "φ": "f", "χ": "h", "ψ": "ps",
    "α": "a", "ε": "e", "η": "i", "ι": "i", "ο": "o", "υ": "i", "ω": "o",
}
ACCENTED = {"a": "á", "e": "é", "i": "í", "o": "ó", "u": "ú"}


def _letters(word):
    """[(базовая буква, ударение?, диерезис?), ...] для одного слова."""
    out = []
    for ch in unicodedata.normalize("NFD", word.lower()):
        if ch == ACUTE and out:
            b, _, d = out[-1]
            out[-1] = (b, True, d)
        elif ch == DIAER and out:
            b, s, _ = out[-1]
            out[-1] = (b, s, True)
        elif unicodedata.category(ch) != "Mn":
            out.append((ch, False, False))
    return out


def _stress(latin, stressed):
    if not stressed:
        return latin
    for i in range(len(latin) - 1, -1, -1):  # ударение на последнюю гласную группы (ou → oú)
        if latin[i] in ACCENTED:
            return latin[:i] + ACCENTED[latin[i]] + latin[i + 1:]
    return latin


def translit_word(word):
    L = _letters(word)
    n = len(L)
    base = lambda k: L[k][0] if 0 <= k < n else ""
    res = []
    i = 0
    while i < n:
        c, s, d = L[i]
        nx, nx_s, nx_d = L[i + 1] if i + 1 < n else ("", False, False)
        pair = c + nx
        if not ("α" <= c <= "ω" or c == "ς"):
            res.append(c)
            i += 1
            continue
        # гласные диграфы (если на второй букве нет диерезиса)
        if pair in ("αι", "ει", "οι", "ου", "υι") and not nx_d:
            lat = {"αι": "e", "ει": "i", "οι": "i", "ου": "ou", "υι": "i"}[pair]
            res.append(_stress(lat, s or nx_s))
            i += 2
            continue
        if pair in ("αυ", "ευ", "ηυ") and not nx_d:
            after = base(i + 2)
            v = "f" if (after in VOICELESS or after == "") else "v"
            res.append(_stress({"α": "a", "ε": "e", "η": "i"}[c], s) + v)
            i += 2
            continue
        # согласные сочетания
        initial = i == 0
        if pair == "μπ":
            res.append("b" if initial else "mb"); i += 2; continue
        if pair == "ντ":
            res.append("d" if initial else "nd"); i += 2; continue
        if pair == "γκ":
            res.append("g" if initial else "ng"); i += 2; continue
        if pair == "γγ":
            res.append("ng"); i += 2; continue
        if pair in ("γξ", "γχ"):
            res.append("n" + SIMPLE[nx]); i += 2; continue
        if pair == "τσ":
            res.append("ts"); i += 2; continue
        if pair == "τζ":
            res.append("dz"); i += 2; continue
        if c == "γ":
            rest = base(i + 1) + base(i + 2)
            # γι/γει/γοι/γυ + гласная → y + гласная (γιορτή → yortí)
            for glide in ("ει", "οι", "ι", "υ", "η"):
                if rest.startswith(glide) and base(i + 1 + len(glide)) in VOWELS and not L[i + len(glide)][1]:
                    res.append("y")
                    i += 1 + len(glide)
                    break
            else:
                res.append("y" if rest.startswith(FRONT) or nx in ("ε", "η", "ι", "υ") else "gh")
                i += 1
            continue
        if c == nx and c not in VOWELS:  # двойные согласные звучат как одна
            i += 1
            continue
        res.append(_stress(SIMPLE.get(c, c), s))
        i += 1
    out = "".join(res)
    if word.isupper() and len(word) > 1:
        return out.upper()
    if word[:1].isupper():
        return out[:1].upper() + out[1:]
    return out


def translit(text):
    return re.sub(r"[Ͱ-Ͽἀ-῿]+", lambda m: translit_word(m.group(0)), text)


# ---------- сборка ----------

def slug(s):
    s = re.sub(r"[^\w]+", "_", s.lower(), flags=re.U).strip("_")
    return s


def parse(path):
    chapter = topic = None
    cards = []
    for lineno, raw in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        line = raw.strip()
        if not line or (line.startswith("#") and not line.startswith("##")):
            continue
        if line.startswith("##"):
            num, chap, topic = [x.strip() for x in line[2:].split("|")]
            chapter = (int(num), chap)
            continue
        parts = [x.strip() for x in line.split(" | ")]
        if len(parts) != 4 or not all(parts):
            sys.exit(f"{path.name}:{lineno}: нужно 4 поля через ' | ': {raw}")
        if chapter is None:
            sys.exit(f"{path.name}:{lineno}: карточка до первой темы")
        greek, meaning, ex_el, ex_ru = parts
        cards.append((chapter, topic, greek, meaning, ex_el, ex_ru))
    return cards


def main():
    cards = parse(SRC)
    seen = {}
    for c in cards:
        key = c[2].lower()
        if key in seen:
            sys.exit(f"Повтор карточки: {c[2]} ({seen[key]} и {c[1]})")
        seen[key] = c[1]
    with OUT.open("w", encoding="utf-8", newline="") as f:
        f.write("#separator:Comma\n#html:false\n#deck column:8\n#tags column:9\n")
        f.write("#columns:Greek,Transliteration,Meaning,Example,ExampleTranslation,Chapter,Topic,Deck,Tags\n")
        w = csv.writer(f, quoting=csv.QUOTE_MINIMAL)
        for (num, chap), topic, greek, meaning, ex_el, ex_ru in cards:
            deck = f"{DECK_ROOT}::{num:02d} {chap}"
            tags = f"cyprus_handbook ch{num:02d} {slug(topic)}"
            w.writerow([greek, translit(greek), meaning, ex_el, ex_ru, f"{num}. {chap}", topic, deck, tags])
    chapters = sorted({c[0] for c in cards})
    topics = {c[1] for c in cards}
    print(f"{len(cards)} карточек, {len(chapters)} глав, {len(topics)} тем → {OUT.name}")


if __name__ == "__main__":
    main()
