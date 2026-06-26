#ifndef __COMMON_H
#define __COMMON_H

struct io_event_t {
    unsigned int pid;
    unsigned int sector;
    unsigned long long latency_ns;
    char comm[16];
};

#endif /* __COMMON_H */