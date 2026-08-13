"""Memory-pressure analysis tools for the SysGent agent."""

# OpenAI function calling schema for query_mem_pressure
QUERY_MEM_PRESSURE_SCHEMA = {
    "type": "function",
    "function": {
        "name": "query_mem_pressure",
        "description": "获取当前系统的内存压力数据，按进程(TGID)分组，包含两块："
                       "① 直接回收延迟——进程分配内存时因内存不足触发内核同步回收页"
                       "的耗时，反映内存压力/深度回收/OOM 风险；"
                       "② 页分配计数——每个进程在聚合窗口内的页分配次数，反映内存"
                       "churn/疑似泄漏。无需任何参数，直接调用即可获取最新数据。",
        "parameters": {
            "type": "object",
            "properties": {},
            "required": []
        }
    }
}


def query_mem_pressure(subscriber) -> str:
    """Execute the tool: get current memory-pressure data from subscriber."""
    return subscriber.get_formatted_mem()
