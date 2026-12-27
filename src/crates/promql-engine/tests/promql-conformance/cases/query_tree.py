# SPDX-License-Identifier: GPL-3.0-or-later
"""The tree of a generated query, and its text. The generator builds trees, the shrinker makes them smaller.

A node has a kind, a type (S scalar, V instant vector, M range vector, T string), children and these attributes:

  num {text}, str {text}
  sel {name, match: [(label, operator, value)], offset, at, late, ext}            an instant selector
  mat {name, match, range, offset, at, late, ext}                                 a range selector
  sub {range, step, offset, at, late}           children: [V]                     a subquery
  call {f}                                      children: the arguments
  agg {op, by: ("by" or "without", labels)}     children: [V] or [parameter, V]
  bin {op, bool, on: ("on" or "ignoring", labels), group: ("group_left" or "group_right", labels),
       fill: [(name, text)]}                    children: [left, right]
  neg {op}                                      children: [V or S]                a unary sign
  par {}                                        children: [any]                   parentheses

`late` writes @ before offset; `ext` is smoothed or anchored.
"""
import re

PLAIN = re.compile(r"[a-zA-Z_][a-zA-Z0-9_]*")


class Node:
    __slots__ = ("a", "k", "kids", "t")

    def __init__(self, k, t, kids=(), **a):
        self.k, self.t, self.kids, self.a = k, t, list(kids), a

    def copy(self, kids=None, drop=(), **change):
        a = {key: value for key, value in self.a.items() if key not in drop} | change
        return Node(self.k, self.t, self.kids if kids is None else kids, **a)

    def walk(self):
        yield self
        for kid in self.kids:
            yield from kid.walk()

    def __str__(self):
        a = self.a
        if self.k == "num":
            return a["text"]
        if self.k == "str":
            return quote(a["text"])
        if self.k == "sel":
            return _selector(a) + _modifiers(a)
        if self.k == "mat":
            return f"{_selector(a)}[{a['range']}]{_modifiers(a)}"
        if self.k == "sub":
            return f"{_operand(self.kids[0])}[{a['range']}:{a.get('step') or ''}]{_modifiers(a)}"
        if self.k == "call":
            return f"{a['f']}({', '.join(map(str, self.kids))})"
        if self.k == "agg":
            by = f" {_labelled(a['by'])} " if a.get("by") else ""
            return f"{a['op']}{by}({', '.join(map(str, self.kids))})"
        if self.k == "neg":
            return a["op"] + _operand(self.kids[0])
        if self.k == "par":
            return f"({self.kids[0]})"
        parts = [a["op"], *(["bool"] if a.get("bool") else []),
                 *(_labelled(a[key]) for key in ("on", "group") if a.get(key)),
                 *(f"{which}({text})" for which, text in a.get("fill", ()))]
        return f"{_operand(self.kids[0])} {' '.join(parts)} {_operand(self.kids[1])}"


def quote(text):
    return '"' + text.replace("\\", "\\\\").replace('"', '\\"').replace("\n", "\\n") + '"'


def _label(name):
    return name if PLAIN.fullmatch(name) else quote(name)


def _labelled(clause):
    word, names = clause
    return f"{word} ({', '.join(map(_label, names))})"


def _selector(a):
    name = a.get("name") or ""
    inside = ",".join(f"{_label(label)}{op}{quote(value)}" for label, op, value in a.get("match", ()))
    return name + (f"{{{inside}}}" if inside or not name else "")


def _modifiers(a):
    at = f" @ {a['at']}" if a.get("at") else ""
    offset = f" offset {a['offset']}" if a.get("offset") else ""
    return (f" {a['ext']}" if a.get("ext") else "") + (at + offset if a.get("late") else offset + at)


def _operand(node):
    text = str(node)
    return f"({text})" if node.k in ("bin", "neg") or node.k == "num" and text[0] in "+-" else text
