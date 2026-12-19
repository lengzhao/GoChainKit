"""Read normal-path confirmations from a replica's validated shard chain."""
import base64
import shard_wire


def confirmed(api, reply, get):
    seen, committee = set(), None
    while True:
        block = shard_wire.view(base64.b64decode(reply["data"]))
        header = block["Header"]
        height = header["Height"]
        if not height:
            return 0, reply["id"]
        members = base64.b64decode(header["Committee"])
        count = int.from_bytes(members[:2], "big")
        if len(members) < 34 or not count:
            raise ValueError("missing committee")
        if committee != members[:34]:
            committee = members[:34]
            seen.clear()
        parent = base64.b64decode(header["ParentHash"]).hex()
        index = header["ProducerIndex"]
        if index is not None:
            if not block["Signature"] or index != (height - 1) % count:
                raise ValueError("invalid producer index or signature missing")
            seen.add(index)
        if len(seen) >= 2 * count // 3 + 1:
            return height - 1, parent
        reply = get(api + "/v1/blocks/" + parent)
        previous = shard_wire.view(base64.b64decode(reply["data"]))["Header"]
        if reply["id"] != parent or previous["Height"] != height - 1 or previous["ChainID"] != header["ChainID"]:
            raise ValueError("broken ancestry while counting signatures")
