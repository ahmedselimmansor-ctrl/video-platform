package app.videoplatform.ui.feed

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.unit.dp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.paging.LoadState
import androidx.paging.compose.collectAsLazyPagingItems
import androidx.paging.compose.itemKey
import app.videoplatform.data.api.VideoSummaryDto
import coil.compose.AsyncImage

@Composable
fun FeedScreen(
    onVideoClick: (String) -> Unit,
    viewModel: FeedViewModel = hiltViewModel(),
) {
    val videos = viewModel.feed.collectAsLazyPagingItems()

    LazyColumn(modifier = Modifier.fillMaxSize()) {
        items(
            count = videos.itemCount,
            // A stable key stops Compose from re-composing every card when a
            // new page is appended, and keeps scroll position correct across
            // a refresh.
            key = videos.itemKey { it.videoId },
        ) { index ->
            videos[index]?.let { video ->
                VideoRow(video = video, onClick = { onVideoClick(video.videoId) })
            }
        }

        // Paging exposes load state per direction; only the append spinner
        // belongs at the bottom of the list.
        when (videos.loadState.append) {
            is LoadState.Loading -> item {
                CircularProgressIndicator(modifier = Modifier.padding(16.dp))
            }
            is LoadState.Error -> item {
                Text(
                    text = "Could not load more. Pull to retry.",
                    style = MaterialTheme.typography.bodySmall,
                    modifier = Modifier.padding(16.dp),
                )
            }
            else -> Unit
        }
    }
}

@Composable
private fun VideoRow(video: VideoSummaryDto, onClick: () -> Unit) {
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onClick)
            .padding(bottom = 16.dp),
    ) {
        AsyncImage(
            model = video.thumbnailUrl,
            // Decorative: the title immediately below carries the meaning, and
            // a duplicate description just makes a screen reader repeat itself.
            contentDescription = null,
            contentScale = ContentScale.Crop,
            modifier = Modifier
                .fillMaxWidth()
                .aspectRatio(16f / 9f),
        )

        Text(
            text = video.title,
            style = MaterialTheme.typography.titleSmall,
            maxLines = 2,
            modifier = Modifier.padding(horizontal = 16.dp, vertical = 8.dp),
        )
    }
}
