<template>
  <svg class="waves" viewBox="0 0 1600 800" preserveAspectRatio="none" fill="none" aria-hidden="true">
    <defs>
      <linearGradient id="tide">
        <stop stop-color="#9571ff" />
        <stop offset=".22" stop-color="#827afa" stop-opacity=".55" />
        <stop offset=".45" stop-color="#6b80fc" stop-opacity=".1" />
        <stop offset=".8" stop-color="#4f99fc" stop-opacity=".7" />
        <stop offset="1" stop-color="#38ddf9" />
      </linearGradient>
    </defs>
    <g stroke="url(#tide)" stroke-width="1">
      <path v-for="i in 58" :key="i" :opacity=".15 + .35 * Math.sin(i / 58 * Math.PI)"
        :d="`M-50 ${115 + 4*i} C170 ${140 + 6*i} 256 ${550 - 4*i} 576 ${464 + 2*i} S1130 ${635 - i*5} 1310 ${368 + i*2} S1515 ${150 + 6*i} 1660 ${180 + i*4}`" />
      <path v-for="i in 33" :key="i+60" opacity=".16"
        :d="`M-50 ${495 - 5*i} Q180 ${225 + 7*i} 527 550 T1225 494 Q1400 ${150 + 10*i} 1650 ${550 - 7*i}`" />
    </g>
  </svg>
</template>
