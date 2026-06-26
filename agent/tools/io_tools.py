"""IO latency analysis tools for the SysGent agent."""

# OpenAI function calling schema for query_io_latency_histogram
QUERY_IO_LATENCY_HISTOGRAM_SCHEMA = {
    "type": "function",
    "function": {
        "name": "query_io_latency_histogram",
        "description": "获取当前系统的磁盘IO延迟直方图数据，按进程分组。"
                       "包含每个进程的IO请求总数、P50/P99延迟、平均延迟、"
                       "最大延迟和延迟分布分桶。"
                       "无需任何参数，直接调用即可获取最新数据。",
        "parameters": {
            "type": "object",
            "properties": {},
            "required": []
        }
    }
}


def query_io_latency_histogram(subscriber) -> str:
    """Execute the tool: get current IO latency histogram from subscriber."""
    return subscriber.get_formatted_histogram()