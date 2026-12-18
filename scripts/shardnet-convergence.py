"""Check every member and follower of a full-verification network.

Run with network.json while the network is producing. For each shard, wait
until all replicas finalize beyond the highest initially observed tip.

Every sampled finality checkpoint (height, ID) of every replica is kept:
- a replica's finalized height never decreases and the ID it reports for a
  height never changes;
- two replicas of a shard never report different IDs for one finalized
  height;
- at the end every replica's canonical block at each recorded checkpoint at
  or below its own finalized height is that checkpoint's ID, and all
  replicas agree on the canonical block at the target height.
"""
import base64
import concurrent.futures
import json
import sys
import time
import urllib.request


def get(url):
    with urllib.request.urlopen(url, timeout=5) as response:
        return json.load(response)


def head(api):
    reply = get(api + "/v1/chain/head")
    header = json.loads(base64.b64decode(reply["data"]))["Header"]
    height = header["Height"]
    if not height:
        return 0, 0, reply["id"]
    checkpoint = json.loads(base64.b64decode(header["Finality"]))["Finalized"]
    if checkpoint["Height"] > height:
        raise ValueError(f"{api}: checkpoint above head")
    return height, checkpoint["Height"], base64.b64decode(checkpoint["ID"]).hex()


def canonical(url, sid, height):
    ids = get(f"{url}/v1/shards/{sid}/heights/{height}").get("ids") or []
    if len(ids) != 1:
        raise ValueError(f"{url}: no single canonical block of shard {sid} at {height}: {ids}")
    return ids[0]


class Checkpoints:
    """Finality checkpoints observed per replica and per shard."""

    def __init__(self, replicas):
        self.shard = {u: s for s, group in replicas.items() for u in group}
        self.latest = {}  # url -> (finalized height, ID)
        self.by_replica = {u: {} for u in self.shard}  # url -> {height: ID}
        self.by_shard = {s: {} for s in replicas}  # sid -> {height: (ID, url)}

    def record(self, url, height, block):
        old = self.latest.get(url)
        if old is not None and height < old[0]:
            raise ValueError(f"{url}: finality moved back from {old[0]} to {height}")
        mine = self.by_replica[url].setdefault(height, block)
        if mine != block:
            raise ValueError(f"{url}: finalized {mine} then {block} at height {height}")
        sid = self.shard[url]
        first, by = self.by_shard[sid].setdefault(height, (block, url))
        if first != block:
            raise ValueError(f"shard {sid}: {url} finalized {block} at height {height}, "
                             f"{by} finalized {first}")
        self.latest[url] = (height, block)

    def verify(self, url):
        """Compare url's canonical chain with every checkpoint it has finalized."""
        sid = self.shard[url]
        top = self.latest[url][0]
        for height, (block, by) in sorted(self.by_shard[sid].items()):
            if height > top:
                break
            got = canonical(url, sid, height)
            if got != block:
                raise ValueError(f"{url}: canonical {got} at finalized height {height}, "
                                 f"checkpoint {block} (from {by})")


def check(network, timeout, interval=2):
    replicas = {s["id"]: [] for s in network["shards"]}
    for shard in network["shards"]:
        for node in shard["nodes"]:
            followers = node.get("follow", [])
            ids = [shard["id"]] + [f["shard"] for f in followers]
            if node["verify"] != "full" or sorted(ids) != sorted(replicas):
                raise ValueError(f"{node['member']}: incomplete verification scope")
            for sid, endpoint in zip(ids, [node] + followers):
                replicas[sid].append(endpoint["api"])
    urls = [url for group in replicas.values() for url in group]
    if not urls or len(set(urls)) != len(urls) or any(not v for v in replicas.values()):
        raise ValueError("missing or duplicate replica endpoint")
    marks = Checkpoints(replicas)
    deadline = time.monotonic() + timeout
    with concurrent.futures.ThreadPoolExecutor(6) as workers:
        def sample():
            current = dict(zip(urls, workers.map(head, urls)))
            for url, (_, height, block) in current.items():
                marks.record(url, height, block)
            return current

        current = sample()
        targets = {s: max(current[u][0] for u in group) + 1 for s, group in replicas.items()}
        while True:
            pending = [(u, current[u][1], targets[s]) for s, group in replicas.items()
                       for u in group if current[u][1] < targets[s]]
            if not pending:
                break
            if time.monotonic() >= deadline:
                raise TimeoutError(f"finality stalled (api, finalized, required): {pending}")
            time.sleep(interval)
            current = sample()

        list(workers.map(marks.verify, urls))
        for sid, group in replicas.items():
            hashes = set(workers.map(lambda u: canonical(u, sid, targets[sid]), group))
            if len(hashes) != 1:
                raise ValueError(f"shard {sid}: conflicting finalized blocks {hashes}")
            target = marks.by_shard[sid].get(targets[sid])
            if target is not None and target[0] not in hashes:
                raise ValueError(f"shard {sid}: target checkpoint {target[0]} at height "
                                 f"{targets[sid]} changed to {hashes}")
            checked = sum(1 for h in marks.by_shard[sid] if h <= min(marks.latest[u][0] for u in group))
            print(f"shard {sid}: {len(group)} replicas agree at finalized height "
                  f"{targets[sid]}: {hashes.pop()} ({checked} common checkpoints verified)")


if __name__ == "__main__":
    with open(sys.argv[1]) as manifest:
        check(json.load(manifest), int(sys.argv[2]) if len(sys.argv) > 2 else 90)
