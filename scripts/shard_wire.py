"""Definite-length CBOR subset for drill fixtures and inspecting node responses."""
import base64
import io


def loads(data):
    stream = io.BytesIO(data)

    def take(n):
        if n > len(data) - stream.tell():
            raise ValueError("truncated CBOR")
        return stream.read(n)

    def read(depth):
        if depth > 32:
            raise ValueError("CBOR nesting limit")
        major, n = divmod(take(1)[0], 32)
        if major == 7 and n in (20, 21, 22):
            return (False, True, None)[n - 20]
        if major > 5 or n > 27:
            raise ValueError("unsupported CBOR type")
        if n >= 24:
            n = int.from_bytes(take(1 << (n - 24)), "big")
        if major == 0:
            return n
        if major == 1:
            return -1 - n
        if major == 2:
            return take(n)
        if major == 3:
            return take(n).decode()
        if n > (1 << 20 if major == 4 else 1 << 16):
            raise ValueError("CBOR collection limit")
        if major == 4:
            return [read(depth + 1) for _ in range(n)]
        result = {}
        for _ in range(n):
            key = read(depth + 1)
            if not isinstance(key, (str, bytes, int)) or key in result:
                raise ValueError("invalid CBOR key")
            result[key] = read(depth + 1)
        return result

    value = read(0)
    if stream.read(1):
        raise ValueError("trailing CBOR")
    return value


def dumps(value):
    def head(major, n):
        if n < 24:
            return bytes([major * 32 + n])
        for i, width in enumerate((1, 2, 4, 8)):
            if n < 1 << (8 * width):
                return bytes([major * 32 + 24 + i]) + n.to_bytes(width, "big")
        raise ValueError("integer overflow")

    if value is None:
        return b"\xf6"
    if isinstance(value, bool):
        return b"\xf5" if value else b"\xf4"
    if isinstance(value, int):
        return head(0, value) if value >= 0 else head(1, -1 - value)
    if isinstance(value, bytes):
        return head(2, len(value)) + value
    if isinstance(value, str):
        raw = value.encode()
        return head(3, len(raw)) + raw
    if isinstance(value, list):
        return head(4, len(value)) + b"".join(map(dumps, value))
    if isinstance(value, dict):
        items = sorted((dumps(k), dumps(v)) for k, v in value.items())
        return head(5, len(items)) + b"".join(k + v for k, v in items)
    raise TypeError(type(value))


def view(data):
    """Expose block byte fields in the same Base64 form as HTTP JSON."""
    def convert(v):
        if isinstance(v, bytes):
            return base64.b64encode(v).decode()
        if isinstance(v, list):
            return list(map(convert, v))
        if isinstance(v, dict):
            return {k: convert(x) for k, x in v.items()}
        return v
    return convert(loads(data))
