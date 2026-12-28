---
title: Релизы
sidebar: false
outline: 2
---

<script setup>
import releases from './.generated/releases.json'
const date = new Intl.DateTimeFormat('ru-RU', { dateStyle: 'long', timeZone: 'UTC' })
</script>

# Релизы

<section v-for="release in releases" :key="release.tag" class="release">
  <h2 :id="release.tag" tabindex="-1">
    <a class="header-anchor" :href="'#' + release.tag" :aria-label="release.tag" />
    {{ release.tag }}
  </h2>
  <div class="release-meta">
    <time :datetime="release.date">{{ date.format(new Date(release.date)) }}</time>
    <a :href="`https://github.com/ITG-Labs/Sylph/releases/tag/${release.tag}`">Файлы на GitHub ↗</a>
  </div>
  <div v-html="release.html" />
</section>
