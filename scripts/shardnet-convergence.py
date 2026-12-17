"""Check every member and follower of a full-verification network.

Run with network.json while the network is producing. For each shard, wait
until all replicas finalize beyond the highest initially observed tip, then
compare canonical hashes at that common height, including prior checkpoints.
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


def check(network, timeout):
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
    deadline = time.monotonic() + timeout
    with concurrent.futures.ThreadPoolExecutor(6) as workers:
        def sample():
            return dict(zip(urls, workers.map(head, urls)))

        initial = previous = sample()
        targets = {s: max(initial[u][0] for u in group) + 1 for s, group in replicas.items()}
        while True:
            current = sample()
            for url, (_, height, block) in current.items():
                _, old, prior = previous[url]
                if height < old or (height == old and block != prior):
                    raise ValueError(f"{url}: finality changed at {old} -> {height}")
            pending = [(u, current[u][1], targets[s]) for s, group in replicas.items()
                       for u in group if current[u][1] < targets[s]]
            if not pending:
                break
            if time.monotonic() >= deadline:
                raise TimeoutError(f"finality stalled (api, finalized, required): {pending}")
            previous = current
            time.sleep(2)

        for sid, group in replicas.items():
            def verify(url):
                def canonical(height):
                    return get(f"{url}/v1/shards/{sid}/heights/{height}")["ids"][0]
                _, old, prior = initial[url]
                if canonical(old) != prior:
                    raise ValueError(f"{url}: lost finalized block {old}")
                return canonical(targets[sid])
            hashes = set(workers.map(verify, group))
            if len(hashes) != 1:
                raise ValueError(f"shard {sid}: conflicting finalized blocks {hashes}")
            print(f"shard {sid}: {len(group)} replicas agree at finalized height "
                  f"{targets[sid]}: {hashes.pop()}")


if __name__ == "__main__":
    with open(sys.argv[1]) as manifest:
        check(json.load(manifest), int(sys.argv[2]) if len(sys.argv) > 2 else 90)
