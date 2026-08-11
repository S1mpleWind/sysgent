"""CPU scheduling-latency analysis tools for the SysGent agent."""

# OpenAI function calling schema for query_cpu_sched_latency
QUERY_CPU_SCHED_LATENCY_SCHEMA = {
    "type": "function",
    "function": {
        "name": "query_cpu_sched_latency",
        "description": "获取当前系统的CPU调度延迟数据，按线程(TID)分组。"
                       "调度延迟指线程被唤醒到真正运行在CPU上的排队时间，"
                       "反映CPU饱和/竞争程度。包含每个线程的唤醒样本数、"
                       "P50/P99延迟、平均延迟、最大延迟和延迟分布分桶。"
                       "无需任何参数，直接调用即可获取最新数据。",
        "parameters": {
            "type": "object",
            "properties": {},
            "required": []
        }
    }
}


def query_cpu_sched_latency(subscriber) -> str:
    """Execute the tool: get current CPU scheduling-latency data from subscriber."""
    return subscriber.get_formatted_sched_latency()
