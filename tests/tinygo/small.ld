/* The virt machine of QEMU with the code apart from 320 KB of RAM. The guest
 * needs a little less, and an RP2350 has 520 KB. Unlike on a microcontroller, .data is loaded in place:
 * programs for this machine fail to start when it is copied from the code. */
MEMORY
{
    CODE (rx) : ORIGIN = 0x80000000, LENGTH = 4M
    RAM (rw)  : ORIGIN = 0x80400000, LENGTH = 320K
}

SECTIONS
{
    .text : { KEEP(*(.init)) . = ALIGN(4); *(.text.handleInterruptASM) *(.text .text.*) *(.rodata .rodata.*) } >CODE
    .stacks (NOLOAD) :
    {
        . = ALIGN(16);
        . += 2K; _stack_top = .;
        . += 2K; _stack1_top = .;
        . += 2K; _stack2_top = .;
        . += 2K; _stack3_top = .;
    } >RAM
    .data : { . = ALIGN(8); _sdata = .; PROVIDE(__global_pointer$ = . + 2K); *(.sdata .sdata.*) *(.data .data.*) . = ALIGN(4); _edata = .; } >RAM
    .bss : { . = ALIGN(4); _sbss = .; *(.sbss .sbss.*) *(.bss .bss.*) *(COMMON) . = ALIGN(4); _ebss = .; } >RAM
    /DISCARD/ : { *(.eh_frame) }
}

_sidata = _sdata;
_heap_start = ALIGN(_ebss, 16);
_heap_end = ORIGIN(RAM) + LENGTH(RAM);
_globals_start = _sdata;
_globals_end = _ebss;
