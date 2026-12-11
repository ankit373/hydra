# SPDX-License-Identifier: MIT
# Grades one EvalPlus job the way evalplus.eval.unsafe_execute does (Apache-2.0).
# The MBPP+ input rules and oracles are ported from evalplus 0.3.1 data/mbpp.py and
# eval/_special_oracle.py, Copyright the EvalPlus authors, Apache-2.0.
# Prints one line and exits 0 pass, 1 fail, 3 timeout. Usage: python3 -I -B runner.py job.json
import cmath
import contextlib
import copy
import io
import json
import math
import os
import signal
import sys
import time

FAIL, TIMEOUT = 1, 3
LOAD_LIMIT = 10.0
ALARM = {"fired": False}
DENIED = ("socket.", "subprocess.", "os.system", "os.exec", "os.posix_spawn", "os.spawn",
          "os.fork", "os.kill", "os.killpg", "pty.", "ctypes.", "webbrowser.")
WRITES = ("os.remove", "os.rename", "os.rmdir", "os.mkdir", "os.chmod", "os.truncate",
          "os.symlink", "os.link", "shutil.")


class Timeout(BaseException):
    pass


def finish(code, line):
    sys.__stdout__.write(line + "\n")
    sys.__stdout__.flush()
    os._exit(code)


def guard(event, args):
    # No network, no child process, no write outside the working directory.
    if event.startswith(DENIED) or (event == "import" and args[0] in ("ctypes", "_ctypes")):
        raise PermissionError("sandbox: " + event + " is not allowed")
    if event == "open" and writes(args[1], args[2]):
        inside(event, [args[0]])
    if event.startswith(WRITES):
        inside(event, args)


def writes(mode, flags):
    if mode:
        return any(c in mode for c in "wax+")
    return bool(flags & (os.O_WRONLY | os.O_RDWR | os.O_APPEND | os.O_CREAT | os.O_TRUNC))


def inside(event, args):
    paths = [os.fsdecode(a) for a in args if isinstance(a, (str, bytes))]
    if not paths:
        raise PermissionError("sandbox: " + event + " on a descriptor")
    for p in paths:
        real = os.path.realpath(p)
        if real != CWD and not real.startswith(CWD + os.sep):
            raise PermissionError("sandbox: " + event + " outside the working directory")


def on_alarm(*_):
    # A second alarm means the solution swallowed the first: stop the process.
    if ALARM["fired"]:
        finish(TIMEOUT, "timeout: the solution ignored its time limit")
    ALARM["fired"] = True
    raise Timeout()


def limited(limit, f, *args):
    ALARM["fired"] = False
    signal.setitimer(signal.ITIMER_REAL, limit, 0.5)
    try:
        with contextlib.redirect_stdout(io.StringIO()):
            return f(*args)
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)


def call(fn, inp):
    return fn(*copy.deepcopy(inp))


def is_floats(x):
    if isinstance(x, float):
        return True
    return isinstance(x, (list, tuple)) and bool(x) and all(isinstance(i, float) for i in x)


def close(out, exp, atol):
    # np.allclose(out, exp, rtol=1e-07, atol=atol) for a scalar or a flat sequence.
    if type(out) is not type(exp):
        return False
    pairs = list(zip(out, exp)) if isinstance(exp, (list, tuple)) else [(out, exp)]
    if isinstance(exp, (list, tuple)) and len(out) != len(exp):
        return False
    try:  # numpy takes infinities as equal only to themselves
        return all(o == e if cmath.isinf(o) or cmath.isinf(e) else abs(o - e) <= atol + 1e-07 * abs(e)
                   for o, e in pairs)
    except TypeError:
        return False


def poly(xs, x):
    return sum(c * math.pow(x, i) for i, c in enumerate(xs))


# MBPP+ stores tuples, sets and complex numbers as JSON lists and strings.
MBPP_TUPLES = {2, 116, 132, 143, 222, 261, 273, 394, 399, 421, 424, 429, 470, 560, 579,
               596, 616, 630, 726, 740, 744, 809}
MBPP_NESTED_TUPLES = {63, 64, 70, 94, 120, 237, 272, 299, 400, 409, 417, 438, 473, 614, 780}
MBPP_FIRST_ARG_TUPLES = {75, 413, 444, 753}
MBPP_SECOND_ARG_TUPLE = {106, 750}
MBPP_FIRST_ARG_TUPLE = {250, 405, 446, 617, 720, 763, 808}
MBPP_NESTED_TUPLES_TWICE = {259, 401, 445}
MBPP_ALL_TUPLES = {580, 615, 791}
MBPP_SET_EQ = {"similar_elements", "find_char_long", "common_in_nested_lists", "extract_singly",
               "larg_nnum", "intersection_array", "find_dissimilar", "Diff"}
MBPP_NOT_NONE = {"check_str", "text_match_three", "text_starta_endb"}


def all_tuples(x):
    return tuple(all_tuples(i) for i in x) if isinstance(x, list) else x


def mbpp_inputs(task_id, inputs):
    n = int(task_id.split("/")[-1])
    if n in MBPP_TUPLES:
        return [[tuple(a) for a in inp] for inp in inputs]
    if n in MBPP_NESTED_TUPLES:
        return [[[tuple(a) for a in arg] for arg in inp] for inp in inputs]
    if n in MBPP_FIRST_ARG_TUPLES:
        return [[[tuple(a) for a in inp[0]]] + [inp[1]] for inp in inputs]
    if n in MBPP_SECOND_ARG_TUPLE:
        return [[inp[0]] + [tuple(inp[1])] for inp in inputs]
    if n == 115:
        return [[[set(a) if isinstance(a, list) and a else {} for a in inp[0]]] for inp in inputs]
    if n == 124:
        return [(float(inp[0]), complex(inp[1])) for inp in inputs]
    if n in MBPP_FIRST_ARG_TUPLE:
        return [[tuple(inp[0])] + [inp[1]] for inp in inputs]
    if n in MBPP_NESTED_TUPLES_TWICE:
        return [[tuple(tuple(a) for a in arg) for arg in inp] for inp in inputs]
    if n == 278:
        return [[tuple(tuple(a) if isinstance(a, list) else a for a in inp[0])] for inp in inputs]
    if n == 307:
        return [[tuple(inp[0])] + [inp[1], inp[2]] for inp in inputs]
    if n == 722:
        return [[{k: tuple(v) for k, v in inp[0].items()}] + inp[1:] for inp in inputs]
    if n == 252:
        return [[complex(inp[0])] for inp in inputs]
    if n in MBPP_ALL_TUPLES:
        return [all_tuples(inp) for inp in inputs]
    return inputs


def surface_area(base_edge, height):  # Mbpp/581 reads height as the pyramid's, not the face's
    slant = math.sqrt((base_edge / 2) ** 2 + height ** 2)
    return round(base_edge ** 2 + 4 * (base_edge * slant) / 2)


def digit_distance(a, b):  # Mbpp/558 pads the shorter number with zeros
    sa, sb = str(a), str(b)
    width = max(len(sa), len(sb))
    return sum(abs(int(x) - int(y)) for x, y in zip(sa.zfill(width), sb.zfill(width)))


def mbpp_equal(entry, inp, out, exp, atol):
    equal = out == exp
    if entry == "are_equivalent":  # Mbpp/164 has no single right answer
        return True
    if entry == "sum_div":
        return equal or out == 0
    if entry == "surface_Area":
        return equal or abs(out - surface_area(*inp)) <= atol
    if entry == "digit_distance_nums":
        return equal or out == digit_distance(*inp)
    if entry in MBPP_SET_EQ:
        return set(out) == set(exp)
    if entry in MBPP_NOT_NONE:  # exp is whether the reference returned something
        return out == exp if isinstance(out, bool) else exp == (out is not None)
    return equal


def matches(job, inp, out, exp):
    atol = job["atol"]
    if job["entry_point"] == "find_zero":  # HumanEval/32 checks a root, not a value
        return abs(poly(*inp, out)) <= atol
    if job["mbpp"]:
        if mbpp_equal(job["entry_point"], inp, out, exp, atol):
            return True
    elif out == exp:
        return True
    if atol == 0 and is_floats(exp):
        atol = 1e-6
    return atol != 0 and close(out, exp, atol)


def load(code, entry_point):
    env = {}
    exec(compile(code, "solution.py", "exec"), env)
    return env[entry_point]


def main():
    with open(sys.argv[1]) as f:
        job = json.load(f)
    # Mbpp/793 has no plus inputs and stores them as {}.
    inputs = job["base"] + ((job["plus"] or []) if job["use_plus"] else [])
    not_none = job["mbpp"] and job["entry_point"] in MBPP_NOT_NONE
    if job["mbpp"]:
        inputs = mbpp_inputs(job["task_id"], inputs)
    signal.signal(signal.SIGALRM, on_alarm)
    sys.addaudithook(guard)
    ref = limited(0, load, job["reference"], job["entry_point"])
    expected, limits = [], []
    for inp in inputs:
        start = time.perf_counter()
        out = limited(0, call, ref, inp)
        expected.append(out is not None if not_none else out)
        limits.append(max(1.0, 4 * (time.perf_counter() - start)))
    try:
        fn = limited(LOAD_LIMIT, load, job["code"], job["entry_point"])
    except Timeout:
        finish(TIMEOUT, "timeout: loading the solution took over %.0fs" % LOAD_LIMIT)
    except BaseException as e:
        finish(FAIL, "does not load: %s: %s" % (type(e).__name__, str(e)[:200]))
    n = len(inputs)
    for i, inp in enumerate(inputs):
        try:
            ok = limited(limits[i], lambda: matches(job, inp, call(fn, inp), expected[i]))
        except Timeout:
            finish(TIMEOUT, "timeout: input %d of %d over %.1fs" % (i + 1, n, limits[i]))
        except BaseException as e:
            finish(FAIL, "input %d of %d raised %s: %s" % (i + 1, n, type(e).__name__, str(e)[:200]))
        if not ok:
            finish(FAIL, "input %d of %d: wrong output" % (i + 1, n))
    finish(0, "passed %d inputs" % len(inputs))


CWD = os.path.realpath(os.getcwd())
main()
