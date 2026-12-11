// SPDX-License-Identifier: GPL-3.0-or-later
// A freestanding worker avoids installing a compatibility userspace in the guest.
.text
.globl _start
_start:
#if defined(__x86_64__) && defined(__ILP32__)
    // arch/x86/entry/syscalls/syscall_64.tbl, with the x32 bit set.
    mov $(0x40000000 + 29), %eax  // shmget(IPC_PRIVATE, 0, 0)
    xor %edi, %edi
    xor %esi, %esi
    xor %edx, %edx
    syscall
    cmp $-22, %rax               // -EINVAL
    jne failure

    mov $(0x40000000 + 67), %eax  // shmdt(NULL)
    xor %edi, %edi
    syscall
    cmp $-22, %rax
    jne failure

    xor %edi, %edi
    jmp done
failure:
    mov $1, %edi
done:
    mov $(0x40000000 + 60), %eax  // exit(status)
    syscall
#elif defined(__arm__)
    // arch/arm/tools/syscall.tbl, ARM EABI numbers.
    movw r7, #307                // shmget(IPC_PRIVATE, 0, 0)
    mov r0, #0
    mov r1, #0
    mov r2, #0
    svc #0
    cmn r0, #22                  // -EINVAL
    bne failure

    movw r7, #306                // shmdt(NULL)
    mov r0, #0
    svc #0
    cmn r0, #22
    bne failure

    mov r0, #0
    b done
failure:
    mov r0, #1
done:
    mov r7, #1                   // exit(status)
    svc #0
#else
#error Compile this worker for x32 or AArch32.
#endif
