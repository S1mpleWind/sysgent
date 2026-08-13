"""Network analysis tools for the SysGent agent."""

# OpenAI function calling schema for query_net_connect_latency
QUERY_NET_CONNECT_LATENCY_SCHEMA = {
    "type": "function",
    "function": {
        "name": "query_net_connect_latency",
        "description": "获取当前系统的 TCP 建连延迟数据，按进程(TGID) × 目标地址分组。"
                       "建连延迟 = SYN 发出到建连完成(ESTABLISHED)的 TCP 握手耗时"
                       "(客户端侧，仅统计成功建连)，每行标注目标地址/端口，反映网络 RTT/丢包/"
                       "目标网络慢。表格末尾附失败建连计数（拒绝/超时等，窗口内实测）。"
                       "注意：IPv6 目标仅保留低 32 位地址（文档化限制）。"
                       "无需任何参数，直接调用即可获取最新数据。",
        "parameters": {
            "type": "object",
            "properties": {},
            "required": []
        }
    }
}


def query_net_connect_latency(subscriber) -> str:
    """Execute the tool: get current TCP connect-latency data from subscriber."""
    return subscriber.get_formatted_net()
