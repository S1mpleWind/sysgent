#!/usr/bin/env python3
"""Fix Python gRPC generated imports to use absolute package imports."""
import os
import sys


def main():
    target_dir = sys.argv[1] if len(sys.argv) > 1 else "agent/grpc_client"
    for f in os.listdir(target_dir):
        if f.endswith("_pb2.py") or f.endswith("_pb2_grpc.py"):
            path = os.path.join(target_dir, f)
            with open(path, "r") as fh:
                content = fh.read()
            content = content.replace(
                "import agent_pb2",
                "from agent.grpc_client import agent_pb2",
            )
            with open(path, "w") as fh:
                fh.write(content)
    print(f"Fixed imports in {target_dir}")


if __name__ == "__main__":
    main()